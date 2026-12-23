package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/YegorMy/minerva/runner"
)

// Refusal categories by billing, pinned with RefusalBillingPolicy. An early refusal in a
// billed category is charged; in a free category it is free; any other or absent category,
// or an ambiguous stage, is uncertain.
var (
	earlyFreeCategories = map[string]bool{"cyber": true, "general_harms": true}
	billedCategories    = map[string]bool{"bio": true, "frontier_llm": true, "reasoning_extraction": true}
)

func basis(c runner.BillingCertainty, evidence string) *runner.BillingBasis {
	return &runner.BillingBasis{Certainty: c, Policy: RefusalBillingPolicy, Evidence: evidence}
}

func count(n int64) *int64 { return &n }

// noRequest is a completion for the case where no request byte could have left.
func noRequest(status runner.Status, code runner.ErrorCode, detail string) runner.Completion {
	return runner.Completion{Status: status, ErrorCode: code, Diagnostics: runner.Diagnostics{Detail: detail},
		Usage: runner.Usage{ProviderRequests: count(0), Billing: basis(runner.BillingFreeProven, runner.EvidenceNoRequest)}}
}

// afterSend is a completion for a request that may have been processed without a usable answer.
func afterSend(status runner.Status, code runner.ErrorCode, detail string, requests *int64) runner.Completion {
	return runner.Completion{Status: status, ErrorCode: code, Diagnostics: runner.Diagnostics{Detail: detail},
		Usage: runner.Usage{ProviderRequests: requests, Billing: basis(runner.BillingUncertain, runner.EvidenceCancelledAfterSend)}}
}

// outcome maps the transport record of one call to a Completion.
func (b *Backend) outcome(ctx context.Context, req runner.Request, st *callState, callErr error) runner.Completion {
	status := int(st.status.Load())
	// Unsent is proven only when the request never reached the transport, or our own dialer
	// failed before any connection existed. Any other transport proves nothing.
	unsent := st.posts.Load() == 0 || (st.owned && st.dialFailed.Load() && !st.connected.Load())
	if status == 0 {
		switch {
		case ctx.Err() != nil && unsent:
			return noRequest(runner.StatusCancelled, runner.CodeCancelled, "")
		case ctx.Err() != nil:
			return afterSend(runner.StatusUnknown, runner.CodeUnknownOutcome, "stopped after the request may have been sent", nil)
		case st.posts.Load() == 0:
			return noRequest(runner.StatusFailed, runner.CodeInvalidRequest, "request could not be built")
		case unsent:
			return noRequest(runner.StatusFailed, runner.CodeTransport, "transport error before a connection was established")
		default:
			return afterSend(runner.StatusUnknown, runner.CodeUnknownOutcome, "transport error after the request may have been sent", nil)
		}
	}
	one := count(1)
	if status < 200 || status > 299 {
		c := runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeHTTPStatus,
			Diagnostics: runner.Diagnostics{HTTPStatus: status, Detail: "non-2xx response"},
			Usage:       runner.Usage{ProviderRequests: one, Billing: basis(runner.BillingUncertain, runner.EvidenceHTTPErrorUnproven)}}
		return c
	}
	st.mu.Lock()
	raw, rawErr, tooLarge := st.raw, st.rawErr, st.tooLarge
	st.mu.Unlock()
	switch {
	case tooLarge:
		return fail(runner.CodeOutputTooLarge, "response exceeds the byte limit", runner.Usage{ProviderRequests: one, Billing: basis(runner.BillingUncertain, runner.EvidenceUsageIncomplete)})
	case rawErr != nil || raw == nil:
		if ctx.Err() == nil && !errors.Is(callErr, context.Canceled) && rawErr == nil {
			// a 2xx status with no readable body and no error: treat as a malformed answer
			return fail(runner.CodeMalformedResponse, "empty response", runner.Usage{ProviderRequests: one, Billing: basis(runner.BillingUncertain, runner.EvidenceUsageIncomplete)})
		}
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome,
			Diagnostics: runner.Diagnostics{HTTPStatus: status, Detail: "response body read failed"},
			Usage:       runner.Usage{ProviderRequests: one, Billing: basis(runner.BillingUncertain, runner.EvidenceCancelledAfterSend)}}
	}
	return b.classify(raw, req)
}

func fail(code runner.ErrorCode, detail string, u runner.Usage) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: code, Usage: u, Diagnostics: runner.Diagnostics{Detail: detail}}
}

type blockInfo struct {
	texts        []string
	visibleText  bool // any non-empty text or thinking content: the model had produced output
	tool         bool
	fallback     bool
	unknown      bool
	badStructure bool
}

func scanBlocks(items []json.RawMessage) blockInfo {
	var bi blockInfo
	for _, raw := range items {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil || m == nil {
			bi.badStructure = true
			continue
		}
		var typ string
		if json.Unmarshal(m["type"], &typ) != nil || typ == "" {
			bi.badStructure = true
			continue
		}
		// str reports the member's string value; ok is false when it is present but not a
		// JSON string (null included). An absent member reports present=false, ok=true.
		str := func(key string) (s string, present, ok bool) {
			raw, has := m[key]
			if !has {
				return "", false, true
			}
			if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
				return "", true, false
			}
			return s, true, true
		}
		switch {
		case typ == "text":
			s, present, ok := str("text")
			if !present || !ok {
				bi.badStructure = true
				continue
			}
			bi.texts = append(bi.texts, s)
			if s != "" {
				bi.visibleText = true
			}
		case typ == "thinking":
			s, present, ok := str("thinking")
			_, sigPresent, sigOK := str("signature")
			if !ok || !present || !sigOK || !sigPresent {
				bi.badStructure = true
				continue
			}
			if s != "" {
				bi.visibleText = true // dropped from the payload, but proof that output existed
			}
		case typ == "redacted_thinking":
			s, present, ok := str("data")
			if !ok || !present {
				bi.badStructure = true
				continue
			}
			if s != "" {
				bi.visibleText = true
			}
		case typ == "fallback":
			bi.fallback = true
		case strings.HasSuffix(typ, "tool_use"):
			bi.tool = true
		default:
			bi.unknown = true
		}
	}
	return bi
}

// classify turns the raw 2xx body into a Completion (see the outcome table in the package doc).
func (b *Backend) classify(raw []byte, req runner.Request) runner.Completion {
	one := count(1)
	var pu parsedUsage
	malformed := func(detail string) runner.Completion {
		u := pu.usage
		u.ProviderRequests, u.Billing = one, basis(runner.BillingUncertain, runner.EvidenceUsageIncomplete)
		return fail(runner.CodeMalformedResponse, detail, u)
	}
	if runner.ValidateStrictJSON(raw, 32) != nil {
		return malformed("response is not strict JSON") // ambiguous or incomplete JSON: nothing is salvaged
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return malformed("response is not a message object")
	}
	pu = parseUsage(top["usage"]) // independent counters survive a bad envelope
	var typ, role, returned string
	json.Unmarshal(top["type"], &typ)
	json.Unmarshal(top["role"], &role)
	json.Unmarshal(top["model"], &returned)
	var items []json.RawMessage
	if typ != "message" || role != "assistant" || returned == "" || json.Unmarshal(top["content"], &items) != nil || items == nil {
		return malformed("response is not an assistant message")
	}
	var stop string
	hasStop := json.Unmarshal(top["stop_reason"], &stop) == nil && stop != ""
	bi := scanBlocks(items)
	if bi.badStructure {
		return malformed("malformed content block")
	}

	off := nonstandardTier(top["usage"])
	c := runner.Completion{ActualModel: safeModelID(returned), Usage: pu.usage}
	c.Usage.ProviderRequests = one
	set := func(code runner.ErrorCode, detail string, bs *runner.BillingBasis) runner.Completion {
		c.Status, c.ErrorCode, c.Content = runner.StatusFailed, code, nil
		c.Diagnostics = runner.Diagnostics{Detail: detail}
		c.Usage.Billing = tariffGuard(bs, off)
		return c
	}
	unusable := basis(runner.BillingUncertain, runner.EvidenceUsageIncomplete)

	// The tariff of the requested profile applies only to the requested model and one hop.
	if returned != b.profile.Model && (b.profile.ModelRevision == "" || returned != b.profile.ModelRevision) {
		return set(runner.CodeMalformedResponse, "returned model differs from the requested model", basis(runner.BillingUncertain, runner.EvidenceModelMismatch))
	}
	if bi.fallback || pu.fallback {
		return set(runner.CodeMalformedResponse, "response carries a fallback marker", basis(runner.BillingUncertain, runner.EvidenceFallbackMarker))
	}

	chargeable := basis(runner.BillingChargeable, runner.EvidenceStopOther)
	if !pu.valid {
		chargeable = unusable
	}
	switch {
	case hasStop && stop == "refusal":
		return set(runner.CodeRefusal, "model refused", b.refusalBilling(top["stop_details"], bi, pu))
	case hasStop && (stop == "max_tokens" || stop == "model_context_window_exceeded"):
		return set(runner.CodeTruncated, "output truncated", chargeable)
	case bi.tool || stop == "tool_use":
		return set(runner.CodeToolCall, "model requested a tool call", chargeable)
	case !hasStop || stop != "end_turn":
		return set(runner.CodeMalformedResponse, "stop reason is missing or not end_turn", chargeable)
	case bi.unknown:
		return set(runner.CodeMalformedResponse, "unexpected content block", chargeable)
	case !pu.valid:
		return set(runner.CodeMalformedResponse, "usage is missing or malformed", unusable)
	}
	content := strings.Join(bi.texts, "")
	if len(content) > req.Limits.MaxOutputBytes {
		return set(runner.CodeOutputTooLarge, "output exceeds the byte limit", basis(runner.BillingChargeable, runner.EvidenceStopOK))
	}
	c.Status, c.Content = runner.StatusOK, []byte(content)
	c.Usage.Billing = tariffGuard(basis(runner.BillingChargeable, runner.EvidenceStopOK), off)
	return c
}

// refusalBilling applies the raw-response predicate for refusals. Category comes only from
// stop_details.category; the payload is never consulted (its text is gone by then).
func (b *Backend) refusalBilling(details json.RawMessage, bi blockInfo, pu parsedUsage) *runner.BillingBasis {
	if !pu.valid {
		return basis(runner.BillingUncertain, runner.EvidenceUsageIncomplete)
	}
	if bi.unknown || bi.tool {
		return basis(runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory) // an uninterpretable block cannot show that no output existed
	}
	var sd struct {
		Category *string `json:"category"`
	}
	_ = json.Unmarshal(details, &sd)
	if sd.Category == nil || (!earlyFreeCategories[*sd.Category] && !billedCategories[*sd.Category]) {
		return basis(runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory)
	}
	out := *pu.usage.OutputTokens
	switch {
	case out == 0 && bi.visibleText:
		return basis(runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory) // contradictory: no proof of the stage
	case out == 0 && earlyFreeCategories[*sd.Category]:
		return basis(runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree)
	case out == 0:
		return basis(runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled)
	default:
		return basis(runner.BillingChargeable, runner.EvidenceRefusalMidOutput)
	}
}

var modelIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// safeModelID records the returned model only when it looks like a model identifier.
func safeModelID(s string) string {
	if modelIDRE.MatchString(s) {
		return s
	}
	return ""
}
