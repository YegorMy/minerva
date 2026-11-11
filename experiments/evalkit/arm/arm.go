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
	// MaxDeliveredBytes bounds all delivered retrieval material per logical task,
	// bootstrap and repeated or paged portions included.
	MaxDeliveredBytes int `json:"max_delivered_bytes"`
	// MaxBootstrapBytes is the sub-cap for the single bootstrap result. It counts toward
	// MaxDeliveredBytes. Zero means no bootstrap bytes may be delivered, not unlimited.
	// Agent arms of one comparison share the same value; delivered bytes may differ.
	MaxBootstrapBytes int `json:"max_bootstrap_bytes"`
	// MaxModelInputBytes bounds the actual size of every model input (instructions +
	// input + schema, history included). It is part of the spec and therefore of the
	// spec digest, so it cannot change across a resume without drift. Zero means the
	// arm core does not enforce it (the real bridge requires > 0); an input above it
	// ends the task with protocol_error (ErrInputTooLarge) before any registration,
	// reserve or call.
	MaxModelInputBytes int `json:"max_model_input_bytes"`
}

// Validate checks internal consistency of the limits.
func (l Limits) Validate() error {
	switch {
	case l.MaxDecisions < 1:
		return errors.New("arm: MaxDecisions must be >= 1")
	case l.MaxTechnicalRetriesPerDecision < 0:
		return errors.New("arm: MaxTechnicalRetriesPerDecision must be >= 0")
	case l.MaxToolResultBytes < 0 || l.MaxDeliveredBytes < 0 || l.MaxBootstrapBytes < 0 || l.MaxModelInputBytes < 0:
		return errors.New("arm: byte limits must be >= 0")
	case l.MaxToolResultBytes > l.MaxDeliveredBytes:
		return errors.New("arm: MaxToolResultBytes exceeds MaxDeliveredBytes")
	case l.MaxBootstrapBytes > l.MaxDeliveredBytes:
		return errors.New("arm: MaxBootstrapBytes exceeds MaxDeliveredBytes")
	case l.MaxBootstrapBytes > l.MaxToolResultBytes:
		return errors.New("arm: MaxBootstrapBytes exceeds MaxToolResultBytes")
	}
	return nil
}

// ArmSpec is a sealed registry entry. It is data, not behaviour.
type ArmSpec struct {
	ID      ArmID  `json:"id"`
	Version string `json:"version"`
	Kind    Kind   `json:"kind"`
	// Tools is the closed catalog of tools the MODEL may choose. It never contains the
	// bootstrap tool.
	Tools []ToolSpec `json:"tools"`
	// Bootstrap is the optional single executor-scheduled first ToolRequest (static
	// composite retrieve+pack is allowed). It is not offered to the model.
	Bootstrap *ToolSpec `json:"bootstrap,omitempty"`
	Limits    Limits    `json:"limits"`
	// PolicyConfig is canonical bytes for prompt, schema, rendering, retrieval and step
	// policy. It is only PART of the spec semantics, not a trusted identity: the evalkit
	// base hashes the whole canonical spec (ID, Version, Kind, Tools with ArgsSchema,
	// Bootstrap, every limit, PolicyConfig). This package never hashes anything.
	PolicyConfig []byte `json:"policy_config"`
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
	if len(s.PolicyConfig) == 0 {
		return errors.New("arm: spec needs PolicyConfig bytes")
	}
	seen := map[string]bool{}
	check := func(t ToolSpec) error {
		if t.Name == "" || seen[t.Name] {
			return fmt.Errorf("arm: empty or duplicate tool name %q", t.Name)
		}
		if !json.Valid(t.ArgsSchema) {
			return fmt.Errorf("arm: tool %q needs a valid JSON ArgsSchema", t.Name)
		}
		seen[t.Name] = true
		return nil
	}
	for _, t := range s.Tools {
		if err := check(t); err != nil {
			return err
		}
	}
	if s.Bootstrap != nil {
		if err := check(*s.Bootstrap); err != nil {
			return err
		}
		if s.Limits.MaxBootstrapBytes == 0 {
			return errors.New("arm: bootstrap tool needs MaxBootstrapBytes > 0")
		}
	} else if s.Limits.MaxBootstrapBytes != 0 {
		return errors.New("arm: MaxBootstrapBytes set without a bootstrap tool")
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

func (s ArmSpec) isBootstrap(name string) bool {
	return s.Bootstrap != nil && s.Bootstrap.Name == name
}

// StepKind is a kind of executed step in a task history.
type StepKind string

// Step kinds.
const (
	StepModel StepKind = "model"
	StepTool  StepKind = "tool"
)

// Step is one executed or proposed step; Tool is set for StepTool.
type Step struct {
	Kind StepKind
	Tool string
}

// OrderOK checks the allowed order BEFORE any effect: at most one bootstrap ToolRequest
// first, then ModelRequest; after each accepted model tool-decision at most one
// ToolRequest, then the next ModelRequest. Tool-to-tool chains are impossible, the
// bootstrap tool is allowed only as step 0 and the model catalog excludes it, and the
// number of ModelRequests never exceeds MaxDecisions. The executor, not the arm,
// decides step_limit; OrderOK returns a plain error and no outcome. If the spec has a
// Bootstrap, the first step must be that bootstrap tool; model-first is allowed only
// without one. history is an already validated, committed sequence: OrderOK does not
// validate arbitrary history and knows nothing of final/tool ops inside model payloads;
// op checks and the ban on effects after final stay with the executor.
func OrderOK(history []Step, next Step, spec ArmSpec) error {
	var last Step
	models := 0
	for _, h := range history {
		if h.Kind == StepModel {
			models++
		}
		last = h
	}
	switch next.Kind {
	case StepModel:
		if len(history) == 0 && spec.Bootstrap != nil {
			return errors.New("arm: spec has a bootstrap tool; it must be the first step")
		}
		if models >= spec.Limits.MaxDecisions {
			return errors.New("arm: model decision beyond MaxDecisions")
		}
	case StepTool:
		if len(history) == 0 {
			if !spec.isBootstrap(next.Tool) {
				return errors.New("arm: first step must be the bootstrap tool or a model request")
			}
			return nil
		}
		if last.Kind == StepTool {
			return errors.New("arm: tool after tool is not allowed")
		}
		if spec.isBootstrap(next.Tool) {
			return errors.New("arm: bootstrap tool only as the first step")
		}
		if !spec.HasTool(next.Tool) {
			return fmt.Errorf("arm: tool %q not in catalog", next.Tool)
		}
		if models == 0 {
			return errors.New("arm: tool before first model request must be bootstrap")
		}
	default:
		return fmt.Errorf("arm: unknown step kind %q", next.Kind)
	}
	return nil
}

// TaskKey is the logical task `(case, cell, replicate)`; handle tables and resume are
// scoped to it, never case-wide.
type TaskKey struct {
	CaseID    string `json:"case_id"`
	Cell      string `json:"cell"`
	Replicate int    `json:"replicate"`
}

// Valid reports whether all parts are set.
func (k TaskKey) Valid() bool { return k.CaseID != "" && k.Cell != "" && k.Replicate >= 0 }

// ResumeBinding is what an external checkpoint must match before Advance or any effect
// is allowed on resume. SpecDigest is computed by the evalkit base over the full
// canonical ArmSpec, never by this package. State.Version alone is never sufficient.
type ResumeBinding struct {
	SpecDigest   string  `json:"spec_digest"`
	Task         TaskKey `json:"task"`
	StorePin     string  `json:"store_pin"`
	LastStepHash string  `json:"last_step_hash"`
	StateVersion int     `json:"state_version"`
}

// Matches reports whether b equals want and is fully populated.
func (b ResumeBinding) Matches(want ResumeBinding) bool {
	return b == want && b.SpecDigest != "" && b.Task.Valid() && b.StorePin != "" &&
		b.LastStepHash != "" && b.StateVersion > 0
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

// State is opaque arm state. The executor persists it byte-for-byte. Version is the
// state SCHEMA version only; resume compatibility is ResumeBinding, never Version alone.
type State struct {
	Version int    `json:"version"`
	Data    []byte `json:"data"`
}

// Decision is a closed sum: ModelRequest, ToolRequest, Final or Stop.
type Decision interface {
	isDecision()
	// Kind names the variant for journals: "model", "tool", "final", "stop".
	Kind() string
}

// ModelRequest asks the executor for one paid model decision. The executor maps it to
// runner.Request; task/attempt ids, profile, limits, labels and the request fingerprint
// are executor-owned and never assigned by the strategy.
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

// Final is the only success path. Answer is the source of truth; the shared final adapter
// parses citations from it and checks that each handle was DELIVERED in this task. Cited
// is an optional cache that must match the parsed Answer exactly; it is never validated
// instead of Answer. Final does not consume an extra model turn.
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

// EffectiveArgs returns Args, or "{}" when empty. A tool with no arguments is validated
// as {} against its ArgsSchema; empty never bypasses schema validation.
func (t ToolRequest) EffectiveArgs() json.RawMessage {
	if len(t.Args) == 0 {
		return json.RawMessage("{}")
	}
	return t.Args
}

// ValidateDecision is a STRUCTURAL check against the arm's spec; it does not validate
// Args against ArgsSchema (the executor compiles the schema with the Runner's
// CompileSchema at seal and validates Args before any tool effect; an invalid model
// command is a protocol/refusal outcome per pinned policy, not a technical retry).
// A nil decision is invalid. Order is checked separately by OrderOK.
func ValidateDecision(d Decision, spec ArmSpec) error {
	switch v := d.(type) {
	case ModelRequest:
		if v.Input == "" || len(v.Schema) == 0 {
			return errors.New("arm: ModelRequest needs Input and Schema")
		}
	case ToolRequest:
		if !spec.HasTool(v.Name) && !spec.isBootstrap(v.Name) {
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
	// SHA256 is the hex digest of Payload. Usage is deliberately absent: the executor
	// stores the full runner.Usage; the strategy does not need it.
	SHA256 string `json:"sha256"`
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
