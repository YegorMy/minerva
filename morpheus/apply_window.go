package morpheus

import (
	"context"

	"aluna/minerva/model"
)

// ApplyDisposition says what ApplyWindow did.
type ApplyDisposition string

const (
	ApplyDone          ApplyDisposition = "done"
	ApplyBusy          ApplyDisposition = "busy"
	ApplyHeld          ApplyDisposition = "held"
	ApplyStale         ApplyDisposition = "stale"
	ApplyHole          ApplyDisposition = "hole"
	ApplyCommitUnknown ApplyDisposition = "commit_unknown"
)

// ApplyResult is the result of ApplyWindow.
type ApplyResult struct {
	Disposition ApplyDisposition
	Reason      model.ReasonCode
	Install     model.WindowInstall
	ApplyIDs    []string
}

// ApplyWindow stub (phase B red).
func (e *Executor) ApplyWindow(ctx context.Context, jobID string, we model.WorkEpoch) (ApplyResult, error) {
	return ApplyResult{}, model.ErrInvalid
}
