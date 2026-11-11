package arm

import (
	"context"
	"encoding/json"
	"errors"
)

// ExecConfig wires the executor's effects. All fields except ParseCitations and
// ValidateArgs are required.
type ExecConfig struct {
	Journal   StepJournal
	Admission Admission
	Model     ModelCaller
	Tools     ToolDispatcher
	// ProfileID is the pinned backend/profile identity folded into the request
	// fingerprint.
	ProfileID string
	// SpecDigest is the evalkit-base digest of the full canonical ArmSpec.
	SpecDigest string
	// ParseCitations extracts cited handles from a final Answer; nil means none.
	ParseCitations func(answer []byte) ([]Handle, error)
	// ValidateArgs is the seal-compiled schema check; nil skips it.
	ValidateArgs func(tool string, args json.RawMessage) error
}

// Exec is the Executor implementation.
type Exec struct{ cfg ExecConfig }

// NewExecutor returns an executor over cfg.
func NewExecutor(cfg ExecConfig) *Exec { return &Exec{cfg: cfg} }

// Run implements Executor.
func (e *Exec) Run(ctx context.Context, a Arm, task TaskKey, in CaseInput) (Outcome, error) {
	return Outcome{}, errors.New("not implemented")
}
