package sqlite

// RFC-014 P2.3a phase A: apply storage (static first installation and resume). Stubs; the
// implementation lands in the next commit.

import (
	"context"
	"errors"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var _ storage.ApplyStore = (*Store)(nil)

var errNotImplemented = errors.New("p2.3a: not implemented")

func (s *Store) RecordApplyIntent(ctx context.Context, auth model.Auth, in model.ApplyIntent) (model.ApplyRecord, error) {
	return model.ApplyRecord{}, errNotImplemented
}

func (s *Store) ClaimApply(ctx context.Context, auth model.Auth, applyID, owner string, ttl time.Duration) (model.ApplyFence, error) {
	return model.ApplyFence{}, errNotImplemented
}

func (s *Store) ApplyGuarded(ctx context.Context, auth model.Auth, applyID string, fence model.ApplyFence) (model.GuardedApplyResult, error) {
	return model.GuardedApplyResult{}, errNotImplemented
}

func (s *Store) RecordApplyOutcome(ctx context.Context, auth model.Auth, fence model.ApplyFence, o model.ApplyOutcome) error {
	return errNotImplemented
}

func (s *Store) LoadApply(ctx context.Context, auth model.Auth, applyID string) (model.ApplyRecord, model.ApplyPlan, error) {
	return model.ApplyRecord{}, model.ApplyPlan{}, errNotImplemented
}

func (s *Store) LoadWindowInstall(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowInstall, error) {
	return model.WindowInstall{}, errNotImplemented
}
