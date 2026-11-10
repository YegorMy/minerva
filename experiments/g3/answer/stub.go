package answer

import (
	"context"
	"errors"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/retrieve"
	"aluna/minerva/runner"
)

var errNotImplemented = errors.New("answer: not implemented")

// ErrSimulatedCrash is returned when a Fault fires.
var ErrSimulatedCrash = errors.New("answer: simulated crash")

// ProtocolError is a C1 violation; it is never a semantic "no".
type ProtocolError struct{ Reason string }

func (e *ProtocolError) Error() string    { return "protocol_error: " + e.Reason }
func (e *ProtocolError) Code() ident.Code { return ident.CodeProtocol }

func Validate(o Output, pc retrieve.PackedContext) *ProtocolError {
	return &ProtocolError{"not implemented"}
}
func ParseOutput(payload []byte) (Output, *ProtocolError) {
	return Output{}, &ProtocolError{"not implemented"}
}
func (o Output) AnswerSHA() ident.SHA256 { return "" }

func Instructions() string                                     { return "" }
func SchemaBytes() []byte                                      { return nil }
func InstructionsSHA() ident.SHA256                            { return "" }
func SchemaSHA() ident.SHA256                                  { return "" }
func RendererVersionSHA() ident.SHA256                         { return "" }
func RenderInput(query string, payload []byte) (string, error) { return "", errNotImplemented }
func TaskIDFor(cellName, qid string) string                    { return "" }

// Prepare builds the plan from durable retrieval records without writing anything.
func Prepare(runDir string, in PlanInput) (AnswerPlan, Preflight, error) {
	return AnswerPlan{}, Preflight{}, errNotImplemented
}

// Seal writes PLAN.json (0444, atomic, no overwrite), run.db with every task, and the
// allocation line.
func Seal(ctx context.Context, runDir string, in PlanInput) (AnswerPlan, error) {
	return AnswerPlan{}, errNotImplemented
}

// Run dispatches every dispatchable planned task through admission; resume is the same call.
func Run(ctx context.Context, runDir string, b runner.Backend, o RunOptions) (RunReport, error) {
	return RunReport{}, errNotImplemented
}

// Selected reads accepted answers; read-only, no network, no keys.
func Selected(runDir string) (map[string]SelectedAnswer, error) { return nil, errNotImplemented }

// Status counts task states; read-only.
func Status(runDir string) (RunReport, error) { return RunReport{}, errNotImplemented }

// LoadPlan reads and verifies PLAN.json.
func LoadPlan(runDir string) (AnswerPlan, error) { return AnswerPlan{}, errNotImplemented }

// ReserveFor validates the AnswerReserve table for the profile against the production limits
// (64 KiB input plus framing, 16000 output tokens) and returns the per-call reserve.
func ReserveFor(reserve []byte, p runner.Profile) (int64, error) { return 0, errNotImplemented }

// ProductionRequest is the largest request the harness may send for the profile.
func ProductionRequest(p runner.Profile) runner.Request { return runner.Request{} }
