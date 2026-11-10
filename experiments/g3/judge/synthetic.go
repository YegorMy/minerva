package judge

import (
	"context"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/runner"
)

// Synthetic cases on a real (metered) judge: red-phase scaffolding.
const (
	SyntheticScope    = "g3-cal-judge-synth"
	SyntheticStage    = "judge-synthetic"
	SyntheticCallsCap = 60
)

// SyntheticCasesSHA identifies the pre-written case set.
func SyntheticCasesSHA() ident.SHA256 { return ident.HashBytes(syntheticBytes) }

// RunSyntheticMetered is a red-phase stub.
func RunSyntheticMetered(ctx context.Context, runDir string, b runner.Backend, o RunOptions) (SyntheticResult, error) {
	return SyntheticResult{}, ident.Fail(ident.CodeUsage, "not implemented")
}

// SyntheticStatus is a red-phase stub.
func SyntheticStatus(runDir string) (RunReport, error) {
	return RunReport{}, ident.Fail(ident.CodeUsage, "not implemented")
}
