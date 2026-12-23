package morpheus

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// Stop is the typed refusal of a plan that did not finish: a host must not go on to prepare
// from its (possibly empty) task list.
func (s JobSummary) Stop() error {
	switch {
	case s.LeaseLost:
		return model.Reasoned(model.ErrConflict, model.ReasonLeaseLost)
	case s.Busy:
		return model.Reasoned(model.ErrConflict, model.ReasonClaimHeld)
	case s.Interrupt:
		return context.Canceled
	}
	return nil
}
