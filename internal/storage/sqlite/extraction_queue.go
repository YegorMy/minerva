package sqlite

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// QueueAttempt detaches an admitted asynchronous attempt from the short
// processing lease. Its dispatch claim and existing reserve remain unchanged.
// The host persists its prepared request before calling this method.
func (s *Store) QueueAttempt(ctx context.Context, auth model.Auth, fence model.ProcessingFence, attemptID string, token model.ClaimToken) error {
	return s.txn(ctx, "queue_attempt", func(c querier) error {
		job, err := s.fenceJob(ctx, c, auth, fence)
		if err != nil {
			return err
		}
		a, err := loadAttempt(ctx, c, attemptID)
		if err != nil {
			return err
		}
		if a.JobID != job.ID {
			return model.ErrDenied
		}
		w, err := loadWork(ctx, c, a.WorkKey)
		if err != nil {
			return err
		}
		ep, err := loadEpoch(ctx, c, a.WorkKey, a.Epoch)
		if err != nil {
			return err
		}
		if a.Epoch != w.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		if token != model.ClaimToken(a.ClaimSeq) || ep.ClaimSeq != a.ClaimSeq || ep.ClaimAttempt != a.ID {
			return stale(model.ReasonClaimHeld)
		}
		if a.Status == "queued" {
			return nil
		}
		if a.Status != "intent" {
			return reasoned(model.ErrConflict, model.ReasonReuseCompleted)
		}
		_, err = c.ExecContext(ctx, "UPDATE extraction_attempts SET status='queued' WHERE id=? AND status='intent'", attemptID)
		return err
	})
}
