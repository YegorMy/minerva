package sqlite

// RFC-014 P2.2b-b1: compile-only RED stubs. Every method fails with not_implemented; the
// implementation replaces them (and registers migration 008).

import (
	"context"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var _ storage.OutcomeStore = (*Store)(nil)

func errNotImplemented() error { return model.Reasoned(model.ErrInvalid, "not_implemented") }

func (s *Store) LoadJob(ctx context.Context, auth model.Auth, jobID string) (model.JobRecord, error) {
	return model.JobRecord{}, errNotImplemented()
}

func (s *Store) AcquireProcessingLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration) (model.ProcessingFence, error) {
	return model.ProcessingFence{}, errNotImplemented()
}

func (s *Store) RenewLease(ctx context.Context, auth model.Auth, fence model.ProcessingFence, ttl time.Duration) error {
	return errNotImplemented()
}

func (s *Store) RejectAccepted(ctx context.Context, auth model.Auth, rec model.SchemaInvalid, fence model.ProcessingFence) error {
	return errNotImplemented()
}

func (s *Store) RecordMapping(ctx context.Context, auth model.Auth, rec model.MappingRecord, body []byte, fence model.ProcessingFence) error {
	return errNotImplemented()
}

func (s *Store) LoadOutcome(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowOutcome, error) {
	return model.WindowOutcome{}, errNotImplemented()
}

func (s *Store) LoadMapping(ctx context.Context, auth model.Auth, we model.WorkEpoch, selectedOutputSHA, mapperID string) (model.MappingRecord, []byte, error) {
	return model.MappingRecord{}, nil, errNotImplemented()
}

func (s *Store) ListUnmapped(ctx context.Context, auth model.Auth, jobID string) ([]model.WorkEpoch, error) {
	return nil, errNotImplemented()
}

func (s *Store) AdmitAndClaimFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, req model.AdmitRequest) (model.Claim, error) {
	return model.Claim{}, errNotImplemented()
}

func (s *Store) ReclaimAcceptedFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, we model.WorkEpoch) (model.ClaimToken, error) {
	return 0, errNotImplemented()
}
