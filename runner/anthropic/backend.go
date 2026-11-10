// Package anthropic implements runner.Backend over the native Anthropic Messages API using the
// official Go SDK.
//
// Policy:
//
//   - One POST /v1/messages per Generate, non-streaming. No retries (SDK max retries 0), no
//     redirects, no request replay, no fallback, no tools, no cache_control, no prefill, no
//     temperature/top_p/top_k. A transport wrapper counts requests and refuses a second one.
//   - The client is built only from explicit options: the API key is handed in by the caller
//     (config.New reads it from the variable named in the profile; this package never reads
//     the environment), the base URL comes from the Profile, and the SDK's environment
//     defaults are switched off (option.WithoutEnvironmentDefaults).
//   - The wire profile is fixed: output_config.format (JSON schema) plus output_config.effort,
//     adaptive thinking with display omitted, the anthropic-version header from the Profile.
//   - The raw response is bounded and read by the transport wrapper before the SDK decodes it;
//     this package parses the raw bytes itself (strict JSON, required usage fields present),
//     so SDK zero values never stand for reported zeros. Thinking blocks are dropped.
//   - Outcomes follow the table in classify.go; each carries a typed billing basis
//     (chargeable, free_proven or uncertain). Unsent is claimed only when no connection was
//     ever acquired; any later failure is unknown.
//   - Diagnostics are fixed short phrases and the HTTP status. They never carry prompt,
//     response text, provider error bodies, URLs or keys.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"

	"aluna/minerva/runner"
)

const (
	// Kind is the backend kind in Profile and Identity.
	Kind = "anthropic"
	// AdapterVersion changes when request or response handling changes semantically.
	AdapterVersion = "anthropic/2"
	// DefaultBaseURL is the production endpoint recorded in the Profile when settings give none.
	DefaultBaseURL = "https://api.anthropic.com"
	// DefaultAPIVersion is the anthropic-version header the adapter pins by default.
	DefaultAPIVersion = "2026-10-21"
	// ThinkingAdaptiveOmitted is the only thinking mode of this adapter version.
	ThinkingAdaptiveOmitted = "adaptive-omitted"
	// RefusalBillingPolicy is the pinned provenance of the billing classification below.
	RefusalBillingPolicy = "anthropic-refusal-billing/2026-11-10"

	defaultMaxRequestBytes  = 4 << 20
	defaultMaxResponseBytes = 4 << 20
	// requestTimeoutCeiling is only a ceiling for the SDK: the caller's context owns the deadline.
	requestTimeoutCeiling = 24 * time.Hour
)

// Options configures a Backend.
type Options struct {
	// Profile is the single effective identity; it is validated, fingerprinted by Run and used for the wire.
	Profile runner.Profile
	// APIKey is the already-resolved key. This package never reads the environment.
	APIKey string
	// HTTPClient is optional; tests pass an httptest client. Its CheckRedirect is replaced.
	HTTPClient *http.Client
	// BaseURL is an optional override that must equal Profile.BaseURL: there is one effective endpoint.
	BaseURL string
	// MaxRequestBytes bounds the serialized request body (default 4 MiB).
	MaxRequestBytes int
	// MaxResponseBytes bounds the raw response body before any decoding (default 4 MiB).
	MaxResponseBytes int
	// ClientTimeout is an optional explicit per-request limit. Zero means none: the caller's
	// context is the only deadline.
	ClientTimeout time.Duration
}

// Backend is safe for concurrent use.
type Backend struct {
	profile runner.Profile
	client  sdk.Client
	maxReq  int
	maxResp int
}

var _ runner.Backend = (*Backend)(nil)

func invalid(format string, a ...any) error {
	return fmt.Errorf("runner/anthropic: "+format+": %w", append(a, runner.ErrInvalid)...)
}

var supportedEfforts = map[string]bool{"low": true, "medium": true, "high": true, "max": true}

// New validates o and builds a Backend. It sends nothing.
func New(o Options) (*Backend, error) {
	p := o.Profile
	switch {
	case p.Kind != Kind:
		return nil, invalid("profile kind must be %s", Kind)
	case p.AdapterVersion != AdapterVersion:
		return nil, invalid("profile adapter_version must be %s", AdapterVersion)
	case p.Model == "":
		return nil, invalid("profile model is required")
	case p.MaxOutputTokens <= 0 || p.MaxOutputTokens > runner.MaxOutputTokensCap:
		return nil, invalid("profile max_output_tokens must be positive and within the cap")
	case p.Temperature != nil:
		return nil, fmt.Errorf("runner/anthropic: temperature is not sent by this backend: %w", runner.ErrUnsupported)
	case p.TokenLimitParam != "":
		return nil, fmt.Errorf("runner/anthropic: token_limit_param does not apply: %w", runner.ErrUnsupported)
	case p.JSONSchemaMode != runner.SchemaModeNative || p.SchemaFraming != "":
		return nil, fmt.Errorf("runner/anthropic: only native schema mode is supported: %w", runner.ErrUnsupported)
	case !supportedEfforts[p.ReasoningEffort]:
		return nil, fmt.Errorf("runner/anthropic: reasoning_effort must be low, medium, high or max: %w", runner.ErrUnsupported)
	case p.APIVersion == "":
		return nil, invalid("profile api_version is required")
	case p.Thinking != ThinkingAdaptiveOmitted:
		return nil, fmt.Errorf("runner/anthropic: thinking must be %s: %w", ThinkingAdaptiveOmitted, runner.ErrUnsupported)
	case strings.TrimSpace(o.APIKey) == "":
		return nil, invalid("an API key is required")
	case o.MaxRequestBytes < 0 || o.MaxResponseBytes < 0 || o.ClientTimeout < 0:
		return nil, invalid("limits and timeout must not be negative")
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid("profile base_url must be an http(s) URL without credentials, query or fragment")
	}
	if o.BaseURL != "" && o.BaseURL != p.BaseURL {
		return nil, invalid("BaseURL override conflicts with the profile base_url")
	}
	b := &Backend{profile: p, maxReq: o.MaxRequestBytes, maxResp: o.MaxResponseBytes}
	if b.maxReq == 0 {
		b.maxReq = defaultMaxRequestBytes
	}
	if b.maxResp == 0 {
		b.maxResp = defaultMaxResponseBytes
	}
	hc := &http.Client{}
	if o.HTTPClient != nil {
		c := *o.HTTPClient
		hc = &c
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// Positive "nothing was sent" evidence exists only on a transport this package builds and
	// owns: its dialer records a failed dial. A caller-supplied transport (even a stock
	// *http.Transport, which can delegate through RegisterProtocol) proves nothing.
	owned := hc.Transport == nil
	inner := hc.Transport
	if owned {
		// Built from scratch: http.DefaultTransport is never read (an application may have
		// replaced it). Proxy is nil on purpose: proxy environment variables are not honoured,
		// consistent with the SDK's environment defaults being off.
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		dial := dialer.DialContext
		tr := &http.Transport{
			Proxy:                 nil,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			if err != nil {
				if st, _ := ctx.Value(stateKey{}).(*callState); st != nil {
					st.dialFailed.Store(true)
				}
			}
			return c, err
		}
		inner = tr
	}
	hc.Transport = &countingTransport{inner: inner, maxResp: int64(b.maxResp), owned: owned}
	timeout := requestTimeoutCeiling
	if o.ClientTimeout > 0 {
		timeout = o.ClientTimeout
	}
	b.client = sdk.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey(o.APIKey),
		option.WithBaseURL(p.BaseURL),
		option.WithMaxRetries(0),
		option.WithHTTPClient(hc),
		option.WithHeader("anthropic-version", p.APIVersion),
		option.WithRequestTimeout(timeout),
		// The SDK has its own telemetry path that WithoutEnvironmentDefaults does not touch:
		// switch spans, trace-context headers and content capture off explicitly.
		option.WithoutOpenTelemetry(),
		option.WithOpenTelemetryPropagation(false),
		option.WithOpenTelemetryTracesContentMode(option.OpenTelemetryContentModeMetadataOnly),
	)
	return b, nil
}

// Profile returns the profile fixed at New.
func (b *Backend) Profile() runner.Profile { return b.profile }

// Generate performs one Messages request.
func (b *Backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	if ctx.Err() != nil {
		return noRequest(runner.StatusCancelled, runner.CodeCancelled, "")
	}
	params, err := b.params(req)
	if err != nil {
		return noRequest(runner.StatusFailed, runner.CodeInvalidRequest, "request cannot be encoded within limits")
	}
	if body, err := json.Marshal(params); err != nil || len(body) > b.maxReq {
		return noRequest(runner.StatusFailed, runner.CodeInvalidRequest, "request body exceeds the byte limit")
	}
	st := &callState{}
	_, callErr := b.client.Messages.New(context.WithValue(ctx, stateKey{}, st), params)
	return b.outcome(ctx, req, st, callErr)
}

func (b *Backend) params(req runner.Request) (sdk.MessageNewParams, error) {
	maxTokens := req.Limits.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = b.profile.MaxOutputTokens
	}
	dec := json.NewDecoder(bytes.NewReader(req.Schema))
	dec.UseNumber()
	var schema map[string]any
	if err := dec.Decode(&schema); err != nil || schema == nil {
		return sdk.MessageNewParams{}, errors.New("schema is not a JSON object")
	}
	exactNumbers(schema)
	p := sdk.MessageNewParams{
		MaxTokens: int64(maxTokens),
		Model:     sdk.Model(b.profile.Model),
		// the tariff is pinned on the request (see tariff.go); speed is never sent
		ServiceTier:  sdk.MessageNewParamsServiceTierStandardOnly,
		InferenceGeo: param.NewOpt(pinnedInferenceGeo),
		Messages:     []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(req.Input))},
		Thinking: sdk.ThinkingConfigParamUnion{OfAdaptive: &sdk.ThinkingConfigAdaptiveParam{
			Display: sdk.ThinkingConfigAdaptiveDisplayOmitted}},
		OutputConfig: sdk.OutputConfigParam{
			Effort: sdk.OutputConfigEffort(b.profile.ReasoningEffort),
			Format: sdk.JSONOutputFormatParam{Schema: schema},
		},
	}
	if req.Instructions != "" {
		p.System = []sdk.TextBlockParam{{Text: req.Instructions}}
	}
	return p, nil
}

// exactNumbers replaces every json.Number (which the SDK's encoder would emit as a string)
// by a json.RawMessage holding the original number text, so the wire value is byte-identical
// to the schema the fingerprint and the local validator describe. Nothing is rounded.
func exactNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		return json.RawMessage(string(x))
	case map[string]any:
		for k, e := range x {
			x[k] = exactNumbers(e)
		}
	case []any:
		for i, e := range x {
			x[i] = exactNumbers(e)
		}
	}
	return v
}

// WireSchema derives the schema sent to the provider from the semantic schema. STUB.
func WireSchema(schema []byte) ([]byte, error) { return schema, nil }
