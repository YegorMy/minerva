// Package openaicompat implements runner.Backend for servers that speak the OpenAI-compatible
// POST {BaseURL}/chat/completions protocol (first target: a local oMLX server).
//
// Policy:
//
//   - One HTTP request per Generate. No retries, no redirects (so a bearer key is never
//     forwarded), bounded request and response bodies.
//   - The request carries model, messages [system=Instructions, user=Input], max_tokens and
//     temperature. response_format json_schema is sent only in SchemaModeNative. In
//     SchemaModePrompt runner.Run has already appended the schema to Instructions; in
//     SchemaModeNone the model never sees the schema and only the common validation applies.
//   - The response envelope must be strict JSON (no duplicate members, valid UTF-8) before any
//     typed decode; otherwise failed/malformed_response.
//   - choices[0].message.content is the payload source. tool_calls, a non-empty refusal,
//     finish_reason "length" or content_filter, and any unexpected finish_reason are failures.
//     Only finish_reason "stop" is success for this non-streaming profile; a missing, null or
//     empty reason is malformed_response. Content is handed back raw; runner.Run does JSON and
//     schema validation.
//   - Usage comes from usage.prompt_tokens / completion_tokens (and cached / reasoning detail
//     when present), only as non-negative integers; anything else is unknown (nil). Cost is
//     never reported. ServerVersion is unknown (empty).
//   - Outcomes: ctx stopped -> cancelled; failure before the request was written (for example
//     connection refused) -> failed/transport with ProviderRequests 0; transport error after
//     the request was written, or a body read error -> unknown; non-2xx -> failed/http_status.
//   - Errors and diagnostics never echo bodies, URLs, input, output or keys.
package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/YegorMy/minerva/runner"
)

const (
	// Kind is the backend kind in Profile and Identity.
	Kind = "openai-compatible"
	// AdapterVersion changes when request or response handling changes semantically.
	AdapterVersion = "openaicompat/1"

	// Token-limit parameter names.
	TokenLimitMaxTokens           = "max_tokens"
	TokenLimitMaxCompletionTokens = "max_completion_tokens"

	defaultMaxResponseBytes = 4 << 20
	maxRequestBytes         = 3 << 20
)

var _ runner.Backend = (*Backend)(nil)

// Config configures a Backend.
type Config struct {
	BaseURL         string   // required, e.g. http://127.0.0.1:3999/v1
	Model           string   // required
	ModelRevision   string   // required exact checkpoint identity supplied by the caller
	Temperature     *float64 // 0..2; nil omits the parameter (provider default)
	TokenLimitParam string   // "max_tokens" (default) or "max_completion_tokens"
	ReasoningEffort string   // optional, ^[a-z]{1,16}$, sent verbatim; the server validates the value
	MaxOutputTokens int      // required, > 0; used when the request sets none
	SchemaMode      string   // runner.SchemaModeNone (default), SchemaModePrompt or SchemaModeNative

	APIKeyEnv  string                      // optional env var NAME holding a bearer key
	LookupEnv  func(string) (string, bool) // default os.LookupEnv
	HTTPClient *http.Client                // optional

	MaxResponseBytes int // default 4 MiB
}

// Backend is safe for concurrent use.
type Backend struct {
	profile  runner.Profile
	endpoint string
	apiKey   string
	client   *http.Client
	maxResp  int
	native   bool
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("runner/openaicompat: "+format+": %w", append(a, runner.ErrInvalid)...)
}

// New validates cfg and builds a Backend. It makes no HTTP request.
func New(cfg Config) (*Backend, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid("BaseURL must be an http(s) URL without credentials, query or fragment")
	}
	if cfg.SchemaMode == "" {
		cfg.SchemaMode = runner.SchemaModeNone // Go API default; settings files must name a mode
	}
	switch {
	case cfg.Model == "":
		return nil, invalid("Model is required")
	case cfg.ModelRevision == "":
		return nil, invalid("ModelRevision is required")
	case cfg.MaxOutputTokens <= 0 || cfg.MaxOutputTokens > runner.MaxOutputTokensCap:
		return nil, invalid("MaxOutputTokens must be positive and within the cap")
	case cfg.Temperature != nil && !(*cfg.Temperature >= 0 && *cfg.Temperature <= 2):
		return nil, invalid("Temperature must be within 0..2")
	case cfg.TokenLimitParam != "" && cfg.TokenLimitParam != TokenLimitMaxTokens && cfg.TokenLimitParam != TokenLimitMaxCompletionTokens:
		return nil, invalid("TokenLimitParam must be max_tokens or max_completion_tokens")
	case cfg.ReasoningEffort != "" && !effortRE.MatchString(cfg.ReasoningEffort):
		return nil, invalid("ReasoningEffort must match ^[a-z]{1,16}$")
	case cfg.SchemaMode != runner.SchemaModeNone && cfg.SchemaMode != runner.SchemaModePrompt && cfg.SchemaMode != runner.SchemaModeNative:
		return nil, invalid("SchemaMode must be none, prompt or native")
	case cfg.MaxResponseBytes < 0:
		return nil, invalid("MaxResponseBytes must not be negative")
	}
	b := &Backend{endpoint: strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions", maxResp: cfg.MaxResponseBytes, native: cfg.SchemaMode == runner.SchemaModeNative}
	if b.maxResp == 0 {
		b.maxResp = defaultMaxResponseBytes
	}
	if cfg.APIKeyEnv != "" {
		lookup := cfg.LookupEnv
		if lookup == nil {
			lookup = os.LookupEnv
		}
		v, ok := lookup(cfg.APIKeyEnv)
		v = strings.TrimSpace(v)
		if !ok || v == "" {
			return nil, invalid("environment variable %s is not set or empty", cfg.APIKeyEnv)
		}
		b.apiKey = v
	}
	client := http.Client{}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	b.client = &client
	framing := ""
	if cfg.SchemaMode == runner.SchemaModePrompt {
		framing = runner.SchemaFramingVersion
	}
	tlp := ""
	if cfg.TokenLimitParam == TokenLimitMaxCompletionTokens {
		tlp = cfg.TokenLimitParam // max_tokens stays empty: backward-compatible fingerprints
	}
	var temp *float64
	if cfg.Temperature != nil {
		t := *cfg.Temperature
		temp = &t
	}
	b.profile = runner.Profile{
		Kind: Kind, BaseURL: strings.TrimRight(cfg.BaseURL, "/"), Model: cfg.Model, ModelRevision: cfg.ModelRevision,
		Temperature: temp, MaxOutputTokens: cfg.MaxOutputTokens, JSONSchemaMode: cfg.SchemaMode, SchemaFraming: framing, AdapterVersion: AdapterVersion,
		TokenLimitParam: tlp, ReasoningEffort: cfg.ReasoningEffort,
	}
	return b, nil
}

// Profile returns the profile fixed at New.
func (b *Backend) Profile() runner.Profile {
	p := b.profile
	if p.Temperature != nil {
		t := *p.Temperature
		p.Temperature = &t // deep copy: callers cannot alter the wire value
	}
	return p
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type       string `json:"type"`
	JSONSchema struct {
		Name   string          `json:"name"`
		Strict bool            `json:"strict"`
		Schema json.RawMessage `json:"schema"`
	} `json:"json_schema"`
}

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []message       `json:"messages"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	ResponseFormat      *responseFormat `json:"response_format,omitempty"`
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason *string `json:"finish_reason"`
		Message      struct {
			Content      *string           `json:"content"`
			Refusal      *string           `json:"refusal"`
			ToolCalls    []json.RawMessage `json:"tool_calls"`
			FunctionCall json.RawMessage   `json:"function_call"`
		} `json:"message"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

var effortRE = regexp.MustCompile(`^[a-z]{1,16}$`)

var uintRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})$`)

// intField returns a non-negative integer from raw, or nil.
func intField(raw json.RawMessage) *int64 {
	s := strings.TrimSpace(string(raw))
	if !uintRE.MatchString(s) {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func nested(m map[string]json.RawMessage, outer, inner string) *int64 {
	raw, ok := m[outer]
	if !ok {
		return nil
	}
	var sub map[string]json.RawMessage
	if json.Unmarshal(raw, &sub) != nil {
		return nil
	}
	return intField(sub[inner])
}

func fail(code runner.ErrorCode, detail string, u runner.Usage) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: code, Usage: u, Diagnostics: runner.Diagnostics{Detail: detail}}
}

func count(n int64) *int64 { return &n }

// Generate performs one chat completion request.
// stopped maps a done context: a deadline that fired after the request was written leaves the
// outcome unknown (the provider may have processed it); anything else is a local cancellation.
func stopped(ctx context.Context, dispatched bool) runner.Completion {
	if dispatched && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome,
			Diagnostics: runner.Diagnostics{Detail: "deadline exceeded after dispatch"}}
	}
	c := runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled}
	if !dispatched {
		c.Usage.ProviderRequests = count(0) // proof that nothing was sent
	}
	return c
}

// Unknown transport is distinct from a timeout so the caller can explicitly allow a
// bounded repeat without retrying deadlines or treating the first call as free.
func unknownTransport(err error, status int, detail string) runner.Completion {
	code := runner.CodeTransport
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
		code = runner.CodeUnknownOutcome
	}
	return runner.Completion{Status: runner.StatusUnknown, ErrorCode: code,
		Diagnostics: runner.Diagnostics{HTTPStatus: status, Detail: detail}}
}

func (b *Backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	if ctx.Err() != nil {
		return stopped(ctx, false)
	}
	body, err := b.encodeRequest(req)
	if err != nil {
		return fail(runner.CodeInvalidRequest, "request body cannot be encoded within limits", runner.Usage{ProviderRequests: count(0)})
	}

	var written atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { written.Store(true) }}
	httpReq, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, b.endpoint, bytes.NewReader(body))
	if err != nil {
		return fail(runner.CodeInvalidRequest, "cannot build request", runner.Usage{ProviderRequests: count(0)})
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if b.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	resp, err := b.client.Do(httpReq)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return stopped(ctx, written.Load())
		case written.Load():
			return unknownTransport(err, 0, "transport error after the request was written")
		default:
			return fail(runner.CodeTransport, "transport error before the request was written", runner.Usage{ProviderRequests: count(0)})
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return stopped(ctx, true)
		}
		// A confirmed non-2xx stays a failure even if the deadline passed meanwhile.
		c := fail(runner.CodeHTTPStatus, "non-2xx response", runner.Usage{ProviderRequests: count(1)})
		c.Diagnostics.HTTPStatus = resp.StatusCode
		return c
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(b.maxResp)+1))
	if err != nil {
		if ctx.Err() != nil {
			return stopped(ctx, true)
		}
		return unknownTransport(err, resp.StatusCode, "response body read failed")
	}
	return b.decodeResponse(raw)
}

// encodeRequest and decodeResponse are shared by synchronous and batch transport.
func (b *Backend) encodeRequest(req runner.Request) ([]byte, error) {
	maxTokens := req.Limits.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = b.profile.MaxOutputTokens
	}
	cr := chatRequest{
		Model:       b.profile.Model,
		Messages:    []message{{"system", req.Instructions}, {"user", req.Input}},
		Temperature: b.profile.Temperature, ReasoningEffort: b.profile.ReasoningEffort,
	}
	if b.profile.TokenLimitParam == TokenLimitMaxCompletionTokens {
		cr.MaxCompletionTokens = maxTokens
	} else {
		cr.MaxTokens = maxTokens
	}
	if b.native {
		rf := &responseFormat{Type: "json_schema"}
		rf.JSONSchema.Name, rf.JSONSchema.Strict, rf.JSONSchema.Schema = "result", true, req.Schema
		cr.ResponseFormat = rf
	}
	body, err := json.Marshal(cr)
	if err != nil || len(body) > maxRequestBytes {
		return nil, invalid("request body cannot be encoded within limits")
	}
	return body, nil
}

func (b *Backend) decodeResponse(raw []byte) runner.Completion {
	used := runner.Usage{ProviderRequests: count(1)}
	if len(raw) > b.maxResp {
		return fail(runner.CodeOutputTooLarge, "response exceeds the byte limit", used)
	}
	var r chatResponse
	if runner.ValidateStrictJSON(raw, 32) != nil {
		return fail(runner.CodeMalformedResponse, "response is not strict JSON", used)
	}
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Choices) == 0 {
		return fail(runner.CodeMalformedResponse, "response is not a chat completion", used)
	}
	var um map[string]json.RawMessage
	if json.Unmarshal(r.Usage, &um) == nil && um != nil { // a non-object usage stays unknown
		used.InputTokens = intField(um["prompt_tokens"])
		used.OutputTokens = intField(um["completion_tokens"])
		used.CacheReadTokens = nested(um, "prompt_tokens_details", "cached_tokens")
		used.CacheWriteTokens = nested(um, "prompt_tokens_details", "cache_write_tokens")
		used.ReasoningTokens = nested(um, "completion_tokens_details", "reasoning_tokens")
	}
	ch := r.Choices[0]
	c := runner.Completion{Usage: used, ActualModel: r.Model}
	finish := ""
	if ch.FinishReason != nil {
		finish = *ch.FinishReason
	}
	setFail := func(code runner.ErrorCode, detail string) runner.Completion {
		c.Status, c.ErrorCode, c.Diagnostics = runner.StatusFailed, code, runner.Diagnostics{Detail: detail}
		return c
	}
	switch {
	case len(ch.Message.ToolCalls) > 0 || len(ch.Message.FunctionCall) > 0 && string(ch.Message.FunctionCall) != "null" || finish == "tool_calls" || finish == "function_call":
		return setFail(runner.CodeToolCall, "model requested a tool call")
	case ch.Message.Refusal != nil && *ch.Message.Refusal != "":
		return setFail(runner.CodeRefusal, "model refused")
	case finish == "length":
		return setFail(runner.CodeTruncated, "output truncated by the token limit")
	case finish == "content_filter":
		return setFail(runner.CodeRefusal, "output blocked by a content filter")
	case finish != "stop":
		return setFail(runner.CodeMalformedResponse, "finish_reason is missing or not stop")
	case ch.Message.Content == nil:
		return setFail(runner.CodeMalformedJSON, "response has no content")
	}
	c.Status, c.Content = runner.StatusOK, []byte(*ch.Message.Content)
	return c
}
