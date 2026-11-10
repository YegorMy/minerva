package anthropic_test

import (
	"math"
	"testing"

	"aluna/minerva/runner"
)

func TestUsageNormalization(t *testing.T) {
	u := usage(100, 50, 900, 200)
	u["cache_creation"] = obj{"ephemeral_5m_input_tokens": 150, "ephemeral_1h_input_tokens": 50}
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
	if res.Status != runner.StatusOK {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	us := res.Usage
	if !eq(us.InputTokens, 1200) || !eq(us.CacheReadTokens, 900) || !eq(us.CacheWriteTokens, 200) || !eq(us.CacheWrite1hTokens, 50) || !eq(us.OutputTokens, 50) {
		t.Fatalf("usage %+v", us)
	}
	if us.ReasoningTokens != nil || !eq(us.ProviderRequests, 1) || us.AdapterAttempts != 1 {
		t.Fatalf("usage %+v", us)
	}
	if us.Cost.Source != runner.CostUnknown || us.Cost.Amount != nil {
		t.Fatalf("a computed or absent cost must never be reported: %+v", us.Cost)
	}
	if certainty(res) != runner.BillingChargeable || evidence(res) != runner.EvidenceStopOK || res.Usage.Billing.Policy == "" {
		t.Fatalf("billing %+v", res.Usage.Billing)
	}
}

func TestThinkingTokensStayInsideOutput(t *testing.T) {
	u := usage(10, 500, 0, 0)
	u["output_tokens_details"] = obj{"thinking_tokens": 400}
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
	if !eq(res.Usage.OutputTokens, 500) || res.Usage.ReasoningTokens != nil {
		t.Fatalf("%+v", res.Usage)
	}
}

func TestCacheCountersOptionalOnlyAsZero(t *testing.T) {
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", obj{"input_tokens": 7, "output_tokens": 3})))))
	if res.Status != runner.StatusOK || !eq(res.Usage.InputTokens, 7) || !eq(res.Usage.CacheReadTokens, 0) || !eq(res.Usage.CacheWriteTokens, 0) || !eq(res.Usage.CacheWrite1hTokens, 0) {
		t.Fatalf("%s %+v", res.Status, res.Usage)
	}
}

func TestNoBreakdownWithWriteLeaves1hUnknown(t *testing.T) {
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", usage(10, 3, 0, 40))))))
	if res.Status != runner.StatusOK || !eq(res.Usage.CacheWriteTokens, 40) || res.Usage.CacheWrite1hTokens != nil {
		t.Fatalf("%s %+v", res.Status, res.Usage)
	}
}

func TestCacheBreakdownMustSumToTotal(t *testing.T) {
	u := usage(10, 3, 0, 40)
	u["cache_creation"] = obj{"ephemeral_5m_input_tokens": 30, "ephemeral_1h_input_tokens": 5}
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse || res.Usage.InputTokens != nil || certainty(res) != runner.BillingUncertain {
		t.Fatalf("%s/%s %+v %q", res.Status, res.ErrorCode, res.Usage, certainty(res))
	}
}

// A05: missing, null, negative, fractional, string and overflowing counters make the whole usage unknown, never zero.
func TestUsageMissingNullNegativeOverflow(t *testing.T) {
	big := int64(math.MaxInt64)
	tests := map[string]obj{
		"missing input":    {"output_tokens": 3},
		"missing output":   {"input_tokens": 3},
		"null input":       {"input_tokens": nil, "output_tokens": 3},
		"null output":      {"input_tokens": 3, "output_tokens": nil},
		"negative input":   {"input_tokens": -1, "output_tokens": 3},
		"negative cache":   {"input_tokens": 3, "output_tokens": 3, "cache_read_input_tokens": -4},
		"null cache":       {"input_tokens": 3, "output_tokens": 3, "cache_creation_input_tokens": nil},
		"fractional":       {"input_tokens": 1.5, "output_tokens": 3},
		"string":           {"input_tokens": "12", "output_tokens": 3},
		"sum overflow":     {"input_tokens": big, "output_tokens": 3, "cache_read_input_tokens": 1},
		"usage not object": nil,
	}
	for name, u := range tests {
		var usageVal any = u
		if u == nil {
			usageVal = []int{1}
		}
		f := newFake(t, replier(200, message("end_turn", nil)))
		body := message("end_turn", nil)
		body["usage"] = usageVal
		f.handler = replier(200, body)
		res := run(t, newBackend(t, f))
		us := res.Usage
		if us.InputTokens != nil || us.OutputTokens != nil || us.CacheReadTokens != nil || us.CacheWriteTokens != nil || us.CacheWrite1hTokens != nil {
			t.Errorf("%s: counters must be unknown: %+v", name, us)
		}
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse {
			t.Errorf("%s: %s/%s", name, res.Status, res.ErrorCode)
		}
		if certainty(res) != runner.BillingUncertain {
			t.Errorf("%s: certainty %q", name, certainty(res))
		}
		if !eq(us.ProviderRequests, 1) {
			t.Errorf("%s: a response arrived, ProviderRequests must be 1: %+v", name, us.ProviderRequests)
		}
	}
}

func TestMissingUsageKeepsStopCodeForRefusalAndTruncation(t *testing.T) {
	body := message("max_tokens", nil)
	delete(body, "usage")
	res := run(t, newBackend(t, newFake(t, replier(200, body))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeTruncated || certainty(res) != runner.BillingUncertain || res.Usage.InputTokens != nil {
		t.Fatalf("%s/%s %q", res.Status, res.ErrorCode, certainty(res))
	}
}
