// Package arm defines the Arm seam: a pure, serialisable strategy protocol between an
// evaluation arm (static or agent) and an executor that owns every effect. It contains
// types and cheap validators only; there is no I/O, model call or storage here.
// See DESIGN.md for the binding invariants.
package arm

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ArmID names an arm implementation, for example "static-raw" or "agent-drill". It is
// never a frozen G3 cell name and must not collide with one.
type ArmID string

// Kind is how an arm obtains context.
type Kind string

const (
	// KindStatic runs bootstrap retrieval then exactly one ModelRequest, then Final.
	KindStatic Kind = "static"
	// KindAgent lets the model choose between a tool and final on each decision.
	KindAgent Kind = "agent"
)

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool { return k == KindStatic || k == KindAgent }

// ToolSpec describes one tool an arm may request.
type ToolSpec struct {
	Name string `json:"name"`
	// ArgsSchema is a JSON Schema (Runner subset) for ToolRequest.Args.
	ArgsSchema json.RawMessage `json:"args_schema"`
}

// Limits are the per-case ceilings the executor enforces. The arm never enforces them.
type Limits struct {
	// MaxDecisions is N: model decisions including the final. A tool chosen on turn N is
	// step_limit and is not executed. Static arms use 1.
	MaxDecisions int `json:"max_decisions"`
	// MaxTechnicalRetriesPerDecision bounds extra paid attempts of one decision.
	MaxTechnicalRetriesPerDecision int `json:"max_technical_retries_per_decision"`
	// MaxToolResultBytes bounds one delivered tool result.
	MaxToolResultBytes int `json:"max_tool_result_bytes"`
	// MaxDeliveredBytes bounds all delivered retrieval material per case, bootstrap and
	// repeated or paged portions included.
	MaxDeliveredBytes int `json:"max_delivered_bytes"`
}

// Validate checks internal consistency of the limits.
func (l Limits) Validate() error {
	switch {
	case l.MaxDecisions < 1:
		return errors.New("arm: MaxDecisions must be >= 1")
	case l.MaxTechnicalRetriesPerDecision < 0:
		return errors.New("arm: MaxTechnicalRetriesPerDecision must be >= 0")
	case l.MaxToolResultBytes < 0 || l.MaxDeliveredBytes < 0:
		return errors.New("arm: byte limits must be >= 0")
	case l.MaxToolResultBytes > l.MaxDeliveredBytes:
		return errors.New("arm: MaxToolResultBytes exceeds MaxDeliveredBytes")
	}
	return nil
}

// ArmSpec is a sealed registry entry. It is data, not behaviour.
type ArmSpec struct {
	ID      ArmID  `json:"id"`
	Version string `json:"version"`
	Kind    Kind   `json:"kind"`
	// Tools is the closed tool catalog.
	Tools  []ToolSpec `json:"tools"`
	Limits Limits     `json:"limits"`
	// Identity is the canonical bytes cell identity hashes (prompt, schema, rendering,
	// retrieval and step policies). This package never hashes it.
	Identity []byte `json:"identity"`
}

// Validate checks structural invariants of the spec.
func (s ArmSpec) Validate() error {
	if s.ID == "" || s.Version == "" {
		return errors.New("arm: spec needs ID and Version")
	}
	if !s.Kind.Valid() {
		return fmt.Errorf("arm: unknown kind %q", s.Kind)
	}
	if err := s.Limits.Validate(); err != nil {
		return err
	}
	if s.Kind == KindStatic && s.Limits.MaxDecisions != 1 {
		return errors.New("arm: static arm must have MaxDecisions == 1")
	}
	if len(s.Identity) == 0 {
		return errors.New("arm: spec needs Identity bytes")
	}
	seen := map[string]bool{}
	for _, t := range s.Tools {
		if t.Name == "" || seen[t.Name] {
			return fmt.Errorf("arm: empty or duplicate tool name %q", t.Name)
		}
		seen[t.Name] = true
	}
	return nil
}

// HasTool reports whether the catalog contains name.
func (s ArmSpec) HasTool(name string) bool {
	for _, t := range s.Tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// CaseInput is everything an arm may know about a case. It deliberately has no gold,
// label, question type or evaluator metadata.
type CaseInput struct {
	// CaseID is the opaque benchmark-assigned case id.
	CaseID string `json:"case_id"`
	// StorePin identifies the immutable per-case store and index snapshot.
	StorePin string `json:"store_pin"`
	Question string `json:"question"`
	// QueryNow is the query-time date framing (the question date).
	QueryNow string `json:"query_now"`
}

// State is opaque, versioned arm state. The executor persists it byte-for-byte.
type State struct {
	Version int    `json:"version"`
	Data    []byte `json:"data"`
}

// Usage mirrors the accounting subset of runner.Usage that an arm may see.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// Decision is a closed sum: ModelRequest, ToolRequest, Final or Stop.
type Decision interface {
	isDecision()
	// Kind names the variant for journals: "model", "tool", "final", "stop".
	Kind() string
}

// ModelRequest asks the executor for one paid model decision. It is a minimal mirror of
// runner.Request; attempt ids, limits and fingerprints are executor-owned.
type ModelRequest struct {
	Instructions string `json:"instructions"`
	Input        string `json:"input"`
	// Schema is the JSON Schema (Runner subset) the payload must satisfy.
	Schema []byte `json:"schema"`
}

// ToolRequest asks the executor to run one allowed tool against the pinned case.
type ToolRequest struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// Final is the only success path: the answer envelope plus the handles it cites.
type Final struct {
	Answer []byte   `json:"answer"`
	Cited  []Handle `json:"cited"`
}

// Stop is an arm-emitted typed terminal outcome.
type Stop struct {
	Code TerminalOutcome `json:"code"`
}

func (ModelRequest) isDecision() {}
func (ToolRequest) isDecision()  {}
func (Final) isDecision()        {}
func (Stop) isDecision()         {}

// Kind implements Decision.
func (ModelRequest) Kind() string { return "model" }

// Kind implements Decision.
func (ToolRequest) Kind() string { return "tool" }

// Kind implements Decision.
func (Final) Kind() string { return "final" }

// Kind implements Decision.
func (Stop) Kind() string { return "stop" }

// ValidateDecision checks a decision against the arm's spec. A nil decision is invalid.
func ValidateDecision(d Decision, spec ArmSpec) error {
	switch v := d.(type) {
	case ModelRequest:
		if v.Input == "" || len(v.Schema) == 0 {
			return errors.New("arm: ModelRequest needs Input and Schema")
		}
	case ToolRequest:
		if !spec.HasTool(v.Name) {
			return fmt.Errorf("arm: tool %q not in catalog", v.Name)
		}
		if len(v.Args) > 0 && !json.Valid(v.Args) {
			return errors.New("arm: ToolRequest.Args is not valid JSON")
		}
	case Final:
		if len(v.Answer) == 0 {
			return errors.New("arm: Final needs Answer")
		}
	case Stop:
		if !v.Code.ArmEmittable() {
			return fmt.Errorf("arm: outcome %q cannot be emitted by an arm", v.Code)
		}
	default:
		return errors.New("arm: nil or unknown decision")
	}
	return nil
}

// Observation is a closed sum of committed facts: ModelObservation or ToolObservation.
// Raw unknown or failed runner results are never observations.
type Observation interface {
	isObservation()
}

// ModelObservation is an accepted model decision payload.
type ModelObservation struct {
	// Payload is the normalised JSON payload of the accepted decision.
	Payload []byte `json:"payload"`
	// SHA256 is the hex digest of Payload.
	SHA256 string `json:"sha256"`
	Usage  Usage  `json:"usage"`
}

// ToolObservation is a committed tool result.
type ToolObservation struct {
	Code ToolCode `json:"code"`
	// Result is the delivered bytes (after any truncation); SHA256 is their hex digest.
	Result []byte `json:"result"`
	SHA256 string `json:"sha256"`
	// Covered is false when the result is known to be partial; Truncated when cut by a cap.
	Covered   bool `json:"covered"`
	Truncated bool `json:"truncated"`
	// DeliveredBytes counts against Limits.MaxDeliveredBytes.
	DeliveredBytes int `json:"delivered_bytes"`
	// StoreIdentity and IndexIdentity pin the immutable store/index the result came from.
	StoreIdentity string `json:"store_identity"`
	IndexIdentity string `json:"index_identity"`
}

func (ModelObservation) isObservation() {}
func (ToolObservation) isObservation()  {}

// Arm is a pure strategy. Implementations must not perform I/O or keep mutable state.
type Arm interface {
	Spec() ArmSpec
	// Begin returns the initial state and first decision for a case.
	Begin(CaseInput) (State, Decision, error)
	// Advance consumes one committed observation and returns the next state and decision.
	Advance(State, Observation) (State, Decision, error)
}
