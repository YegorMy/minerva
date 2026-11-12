// Package runner is Minerva's single interface for generative model calls (belief
// extraction, summaries). Embeddings stay in package embed. It defines the request/result
// contract, usage accounting, one common schema-validation stage and the Run wrapper; a
// Backend only performs the model call. It imports no other minerva package so it can be
// extracted later.
//
// Semantics:
//
//   - One Run makes exactly one backend attempt (Usage.AdapterAttempts = 1). There are no
//     hidden retries. Runner has no cache: a replicate is the same Fingerprint with a new
//     AttemptID and is always executed, never served from a cache.
//   - Timeouts come from the ctx deadline. If ctx has none, Run applies DefaultTimeout.
//   - Status ok means a payload that is exactly one JSON value, valid against the schema
//     subset (see Schema). Refusals, truncation, tool calls, malformed or trailing JSON and
//     oversize output are never ok. failed is a confirmed error or unusable result.
//     cancelled means the attempt was stopped locally (ctx canceled, or a deadline that fired
//     before the request was dispatched); a deadline that fires after dispatch is unknown
//     (the provider may have processed it). Any late
//     payload is discarded, usage the backend actually reported is kept and is otherwise
//     unknown. unknown means the request may have reached
//     the provider but completion is not established.
//   - Model output, the provider envelope and schemas are parsed as strict JSON first
//     (ValidateStrictJSON). MaxOutputBytes bounds the raw content and the normalised payload.
//   - With SchemaModePrompt, Run appends a fixed framing plus the canonical schema to the
//     system Instructions sent to the backend; the fingerprint covers the original
//     Instructions, the schema and the profile (mode and framing version).
//   - Diagnostics never carry prompt, input or model output text, nor secrets.
//   - No token or cost hard caps exist in R1: a request asking for one is rejected as
//     unsupported before any call.
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// Sentinel errors. Run returns an error only for requests rejected before any backend call.
var (
	ErrInvalid     = errors.New("runner: invalid")
	ErrUnsupported = errors.New("runner: unsupported")
	// ErrHosted is wrapped by backend construction when settings target a non-loopback
	// service and hosted use was not explicitly allowed.
	ErrHosted = errors.New("runner: backend targets a remote service")
)

// Status of a Result.
type Status string

const (
	StatusOK        Status = "ok"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
	StatusUnknown   Status = "unknown"
)

// ErrorCode is the small fixed set of failure reasons.
type ErrorCode string

const (
	CodeInvalidRequest    ErrorCode = "invalid_request"
	CodeUnsupported       ErrorCode = "unsupported"
	CodeHTTPStatus        ErrorCode = "http_status"
	CodeTransport         ErrorCode = "transport"
	CodeTruncated         ErrorCode = "truncated"
	CodeRefusal           ErrorCode = "refusal"
	CodeToolCall          ErrorCode = "tool_call"
	CodeMalformedResponse ErrorCode = "malformed_response"
	CodeMalformedJSON     ErrorCode = "malformed_json"
	CodeSchemaViolation   ErrorCode = "schema_violation"
	CodeOutputTooLarge    ErrorCode = "output_too_large"
	CodeCancelled         ErrorCode = "cancelled"
	CodeUnknownOutcome    ErrorCode = "unknown_outcome"
)

func (c ErrorCode) valid() bool {
	switch c {
	case CodeInvalidRequest, CodeUnsupported, CodeHTTPStatus, CodeTransport, CodeTruncated, CodeRefusal,
		CodeToolCall, CodeMalformedResponse, CodeMalformedJSON, CodeSchemaViolation, CodeOutputTooLarge,
		CodeCancelled, CodeUnknownOutcome:
		return true
	}
	return false
}

// Bounds.
const (
	DefaultTimeout        = 120 * time.Second // applied by Run when ctx has no deadline
	DefaultMaxInputBytes  = 256 << 10
	DefaultMaxOutputBytes = 64 << 10
	MaxInputBytesCap      = 1 << 20
	MaxOutputBytesCap     = 1 << 20
	MaxOutputTokensCap    = 1 << 20
	MaxInstructionsBytes  = 64 << 10
	MaxIDBytes            = 256
	MaxLabels             = 32
	MaxLabelKeyBytes      = 64
	MaxLabelValueBytes    = 256
	MaxDiagnosticBytes    = 256
)

// Limits bound one request. Zero MaxInputBytes/MaxOutputBytes select the defaults and
// zero MaxOutputTokens defers to the backend profile. MaxTotalTokens and MaxCost exist only
// so that a request asking for a hard cap can be refused: any non-zero value is unsupported.
type Limits struct {
	MaxInputBytes   int    `json:"max_input_bytes"`
	MaxOutputBytes  int    `json:"max_output_bytes"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	MaxTotalTokens  int64  `json:"max_total_tokens,omitempty"`
	MaxCost         string `json:"max_cost,omitempty"`
}

// Request is one generation attempt.
type Request struct {
	TaskID       string // stable across replicates
	AttemptID    string // unique per attempt; required; not part of the fingerprint
	Instructions string // system text
	Input        string // user text
	Schema       []byte // JSON Schema subset, required
	Labels       map[string]string
	Limits       Limits
}

// Profile is the backend's full semantic identity; every field is part of the fingerprint.
type Profile struct {
	Kind            string   `json:"kind"`
	BaseURL         string   `json:"base_url"`
	Model           string   `json:"model"`
	ModelRevision   string   `json:"model_revision"`
	Temperature     *float64 `json:"temperature"` // nil: not sent, provider default
	MaxOutputTokens int      `json:"max_output_tokens"`
	JSONSchemaMode  string   `json:"json_schema_mode"` // SchemaModeNone, SchemaModePrompt or SchemaModeNative
	// TokenLimitParam is "max_completion_tokens"; empty means max_tokens (kept empty so
	// fingerprints of older profiles do not change). ReasoningEffort is passed verbatim.
	TokenLimitParam string `json:"token_limit_param,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// SchemaFraming is SchemaFramingVersion when JSONSchemaMode is SchemaModePrompt, else "".
	SchemaFraming  string `json:"schema_framing"`
	AdapterVersion string `json:"adapter_version"`
	// APIVersion pins a provider wire version (Anthropic: the anthropic-version header value)
	// and Thinking pins the provider thinking mode ("adaptive-omitted"). Both are empty for
	// older backends and omitted from the encoding, so their fingerprints do not change.
	APIVersion string `json:"api_version,omitempty"`
	Thinking   string `json:"thinking,omitempty"`
}

// JSON-schema modes.
const (
	SchemaModeNone   = "none"   // schema is enforced only by the common validation stage
	SchemaModePrompt = "prompt" // Run appends the schema to the system Instructions
	SchemaModeNative = "native" // schema is also sent to the provider (response_format)

	// SchemaFramingVersion names the exact framing text below; bump it when that text changes.
	SchemaFramingVersion = "runner-schema-framing/1"
	schemaFraming        = "\n\nReturn exactly one JSON value that conforms to this JSON Schema:\n"
)

// Identity says which backend produced a Result. Empty ActualModel / ServerVersion mean unknown.
type Identity struct {
	Kind           string `json:"kind"`
	RequestedModel string `json:"requested_model"`
	ActualModel    string `json:"actual_model"`
	AdapterVersion string `json:"adapter_version"`
	ServerVersion  string `json:"server_version"`
}

// Diagnostics is bounded and free of prompt, input, output text and secrets.
type Diagnostics struct {
	HTTPStatus int    `json:"http_status,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// Result is the outcome of Run.
type Result struct {
	TaskID      string          `json:"task_id"`
	AttemptID   string          `json:"attempt_id"`
	Fingerprint string          `json:"fingerprint"`
	Status      Status          `json:"status"`
	Payload     json.RawMessage `json:"payload,omitempty"` // normalised JSON, only when ok
	ErrorCode   ErrorCode       `json:"error_code,omitempty"`
	Diagnostics Diagnostics     `json:"diagnostics"`
	Usage       Usage           `json:"usage"`
	Backend     Identity        `json:"backend"`
}

// Completion is what a Backend returns. It must not retry. For Status ok, Content is the raw
// model output; Run owns all JSON and schema validation. A backend must honour ctx and set
// Usage.AdapterAttempts to 0 (Run sets it).
type Completion struct {
	Status        Status
	ErrorCode     ErrorCode // required unless Status is ok
	Content       []byte
	Usage         Usage
	ActualModel   string
	ServerVersion string
	Diagnostics   Diagnostics
}

// Backend performs exactly one model call. Implementations must be safe for concurrent use.
// A process-based backend fits the same shape: Generate starts the process, bounds its
// output and maps its exit to a Completion.
type Backend interface {
	Profile() Profile
	// Generate receives a validated, normalised request (default limits filled).
	Generate(ctx context.Context, req Request) Completion
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("runner: "+format+": %w", append(a, ErrInvalid)...)
}

func validText(name, s string, max int, required bool) error {
	switch {
	case required && s == "":
		return invalid("%s is required", name)
	case len(s) > max:
		return invalid("%s exceeds %d bytes", name, max)
	case !utf8.ValidString(s):
		return invalid("%s is not valid UTF-8", name)
	}
	return nil
}

// Prepare validates and normalises req (default limits filled) and compiles its schema. It
// makes no call. Errors wrap ErrInvalid or ErrUnsupported.
func Prepare(req Request) (Request, *Schema, error) {
	if err := validText("TaskID", req.TaskID, MaxIDBytes, true); err != nil {
		return req, nil, err
	}
	if err := validText("AttemptID", req.AttemptID, MaxIDBytes, true); err != nil {
		return req, nil, err
	}
	if err := validText("Instructions", req.Instructions, MaxInstructionsBytes, false); err != nil {
		return req, nil, err
	}
	l := &req.Limits
	if l.MaxTotalTokens != 0 || l.MaxCost != "" {
		return req, nil, fmt.Errorf("runner: token and cost hard caps are not implemented: %w", ErrUnsupported)
	}
	if l.MaxInputBytes < 0 || l.MaxOutputBytes < 0 || l.MaxOutputTokens < 0 {
		return req, nil, invalid("limits must not be negative")
	}
	if l.MaxInputBytes == 0 {
		l.MaxInputBytes = DefaultMaxInputBytes
	}
	if l.MaxOutputBytes == 0 {
		l.MaxOutputBytes = DefaultMaxOutputBytes
	}
	if l.MaxInputBytes > MaxInputBytesCap || l.MaxOutputBytes > MaxOutputBytesCap || l.MaxOutputTokens > MaxOutputTokensCap {
		return req, nil, invalid("limits exceed the hard caps")
	}
	if err := validText("Input", req.Input, l.MaxInputBytes, true); err != nil {
		return req, nil, err
	}
	if len(req.Labels) > MaxLabels {
		return req, nil, invalid("too many labels")
	}
	for k, v := range req.Labels {
		if err := validText("label key", k, MaxLabelKeyBytes, true); err != nil {
			return req, nil, err
		}
		if err := validText("label value", v, MaxLabelValueBytes, false); err != nil {
			return req, nil, err
		}
	}
	s, err := CompileSchema(req.Schema)
	if err != nil {
		return req, nil, err
	}
	return req, s, nil
}

// Fingerprint is the sha256 hex of a canonical encoding of the instructions, input, schema,
// labels, effective limits and the full backend profile. AttemptID and TaskID are excluded.
// The request is normalised first, so default limits equal their explicit values. A
// replicate is the same fingerprint with a new AttemptID.
func Fingerprint(req Request, p Profile) (string, error) {
	req, s, p, _, err := resolve(req, p)
	if err != nil {
		return "", err
	}
	return fingerprint(req, s, p)
}

// resolve is the single validation/normalisation step shared by Fingerprint and Run. It
// prepares the request, normalises the profile (an empty JSONSchemaMode means none; the
// framing version must be set if and only if the mode is prompt; unknown modes are invalid),
// and computes the Instructions the backend will receive (original text plus, in prompt
// mode, the fixed framing and canonical schema), which must fit MaxInstructionsBytes.
func resolve(req Request, p Profile) (Request, *Schema, Profile, string, error) {
	if p.JSONSchemaMode == "" {
		p.JSONSchemaMode = SchemaModeNone
	}
	req, s, err := Prepare(req)
	if err != nil {
		return req, nil, p, "", err
	}
	if p.Kind == "" || p.Model == "" {
		return req, nil, p, "", invalid("backend profile lacks kind or model")
	}
	if !validSchemaMode(p) {
		return req, nil, p, "", invalid("backend profile has an unknown schema mode or framing version")
	}
	instr := req.Instructions
	if p.JSONSchemaMode == SchemaModePrompt {
		instr += schemaFraming + string(s.Canonical())
		if err := validText("effective Instructions", instr, MaxInstructionsBytes, false); err != nil {
			return req, nil, p, "", err
		}
	}
	return req, s, p, instr, nil
}

func fingerprint(req Request, s *Schema, p Profile) (string, error) {
	doc := struct {
		Domain       string            `json:"domain"`
		Instructions string            `json:"instructions"`
		Input        string            `json:"input"`
		Schema       json.RawMessage   `json:"schema"`
		Labels       map[string]string `json:"labels"`
		Limits       Limits            `json:"limits"`
		Profile      Profile           `json:"profile"`
	}{"minerva-runner-fingerprint/1", req.Instructions, req.Input, s.Canonical(), req.Labels, req.Limits, p}
	if doc.Labels == nil {
		doc.Labels = map[string]string{}
	}
	b, err := json.Marshal(doc) // struct order fixed, map keys sorted: deterministic
	if err != nil {
		return "", invalid("cannot encode fingerprint")
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func validSchemaMode(p Profile) bool {
	switch p.JSONSchemaMode {
	case SchemaModeNone, SchemaModeNative:
		return p.SchemaFraming == ""
	case SchemaModePrompt:
		return p.SchemaFraming == SchemaFramingVersion
	}
	return false
}

func clip(s string) string {
	if len(s) <= MaxDiagnosticBytes {
		return s
	}
	s = s[:MaxDiagnosticBytes]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// Run validates req, performs one backend attempt and returns the Result. The returned
// error is non-nil only when the request was rejected before any call (it wraps ErrInvalid
// or ErrUnsupported; the Result then has Status failed and zero attempts).
func Run(ctx context.Context, b Backend, req Request) (Result, error) {
	p := b.Profile()
	res := Result{
		TaskID: req.TaskID, AttemptID: req.AttemptID,
		Backend: Identity{Kind: p.Kind, RequestedModel: p.Model, AdapterVersion: p.AdapterVersion},
		Usage:   Usage{Cost: Cost{Source: CostUnknown}},
	}
	req, schema, p, instr, err := resolve(req, p)
	if err == nil {
		res.Fingerprint, err = fingerprint(req, schema, p)
	}
	if err != nil {
		zero := int64(0)
		res.Usage.ProviderRequests = &zero
		res.Status, res.ErrorCode = StatusFailed, CodeInvalidRequest
		if errors.Is(err, ErrUnsupported) {
			res.ErrorCode = CodeUnsupported
		}
		return res, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultTimeout)
		defer cancel()
	}
	if ctx.Err() != nil {
		zero := int64(0)
		res.Status, res.ErrorCode, res.Usage.ProviderRequests = StatusCancelled, CodeCancelled, &zero
		return res, nil
	}
	sent := req
	sent.Instructions = instr
	c := b.Generate(ctx, sent)
	res.Usage = c.Usage.sanitized()
	res.Usage.AdapterAttempts = 1
	res.Diagnostics = Diagnostics{HTTPStatus: c.Diagnostics.HTTPStatus, Detail: clip(c.Diagnostics.Detail)}
	res.Backend.ActualModel, res.Backend.ServerVersion = clip(c.ActualModel), clip(c.ServerVersion)

	if ctx.Err() != nil {
		// Never accept a payload that arrived after the context ended; usage is kept.
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// Explicit cancellation: stopped locally.
			res.Status, res.ErrorCode = StatusCancelled, CodeCancelled
			res.Diagnostics = Diagnostics{}
			return res, nil
		}
		// A deadline. Nothing was dispatched only if the backend says so (cancelled with no
		// provider request); a confirmed failure keeps its code and HTTP diagnostics (the job
		// layer needs them for retry decisions); anything else is not proof that nothing was
		// sent, so the outcome is unknown.
		switch {
		case c.Status == StatusCancelled && c.ErrorCode == CodeCancelled && res.Usage.ProviderRequests != nil && *res.Usage.ProviderRequests == 0:
			res.Status, res.ErrorCode = StatusCancelled, CodeCancelled
			res.Diagnostics = Diagnostics{}
		case c.Status == StatusFailed && c.ErrorCode.valid() && c.ErrorCode != CodeCancelled && c.ErrorCode != CodeUnknownOutcome:
			res.Status, res.ErrorCode = StatusFailed, c.ErrorCode
		default:
			res.Status, res.ErrorCode = StatusUnknown, CodeUnknownOutcome
			res.Diagnostics = Diagnostics{Detail: "deadline exceeded after dispatch"}
		}
		return res, nil
	}
	switch {
	case c.Status == StatusOK && c.ErrorCode == "":
		payload, code, detail := schema.Validate(c.Content, req.Limits.MaxOutputBytes)
		if code != "" {
			res.Status, res.ErrorCode = StatusFailed, code
			res.Diagnostics = Diagnostics{HTTPStatus: res.Diagnostics.HTTPStatus, Detail: clip(detail)}
			return res, nil
		}
		res.Status, res.Payload = StatusOK, payload
	case c.Status == StatusFailed && c.ErrorCode.valid() && c.ErrorCode != CodeCancelled && c.ErrorCode != CodeUnknownOutcome:
		res.Status, res.ErrorCode = StatusFailed, c.ErrorCode
	case c.Status == StatusUnknown && c.ErrorCode == CodeTransport:
		res.Status, res.ErrorCode = StatusUnknown, CodeTransport
	case c.Status == StatusUnknown && (c.ErrorCode == CodeUnknownOutcome || c.ErrorCode == ""):
		res.Status, res.ErrorCode = StatusUnknown, CodeUnknownOutcome
	default:
		// Backend broke its contract (including claiming cancellation with a live ctx).
		res.Status, res.ErrorCode = StatusUnknown, CodeUnknownOutcome
		res.Diagnostics = Diagnostics{Detail: "backend returned an inconsistent completion"}
	}
	return res, nil
}
