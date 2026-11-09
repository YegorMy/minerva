package sqlite

import (
	"context"
	"errors"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var errNotImplemented = errors.New("not implemented")

var _ storage.JobsStore = (*Store)(nil)

func (s *Store) CreateJob(context.Context, model.Auth, model.JobSpec) (model.JobRecord, error) {
	return model.JobRecord{}, errNotImplemented
}
func (s *Store) AcquireLease(context.Context, model.Auth, string, string, time.Duration) error {
	return errNotImplemented
}
func (s *Store) RecordObserved(context.Context, model.Auth, model.SourceManifest, int64) (model.ConversationProgress, error) {
	return model.ConversationProgress{}, errNotImplemented
}
func (s *Store) MarkSourceStatus(context.Context, model.Auth, string, string, model.ReadStatus) error {
	return errNotImplemented
}
func (s *Store) EnsureWork(context.Context, model.Auth, string, model.WorkSpec) (model.WorkRecord, bool, error) {
	return model.WorkRecord{}, false, errNotImplemented
}
func (s *Store) AdmitAndClaim(context.Context, model.Auth, string, model.AdmitRequest) (model.Claim, error) {
	return model.Claim{}, errNotImplemented
}
func (s *Store) AcceptAttemptResult(context.Context, model.Auth, model.AttemptResult, []byte, model.ClaimToken) (storage.AcceptOutcome, error) {
	return storage.AcceptOutcome{}, errNotImplemented
}
func (s *Store) FinishAttempt(context.Context, model.Auth, model.AttemptResult, model.ClaimToken) error {
	return errNotImplemented
}
func (s *Store) SelectOutput(context.Context, model.Auth, model.WorkEpoch, string, string, model.ClaimToken) (bool, error) {
	return false, errNotImplemented
}
func (s *Store) ReclaimAccepted(context.Context, model.Auth, string, model.WorkEpoch) (model.ClaimToken, error) {
	return 0, errNotImplemented
}
func (s *Store) NewEpoch(context.Context, model.Auth, string, model.ReasonCode, string) (model.WorkEpoch, error) {
	return model.WorkEpoch{}, errNotImplemented
}
func (s *Store) PutArtifact(context.Context, model.Auth, model.ArtifactBlob, model.ArtifactRoot) error {
	return errNotImplemented
}
func (s *Store) ReadArtifact(context.Context, model.Auth, string, model.ArtifactRoot) ([]byte, error) {
	return nil, errNotImplemented
}
func (s *Store) Progress(context.Context, model.Auth, string, string) (model.ConversationProgress, error) {
	return model.ConversationProgress{}, errNotImplemented
}
func (s *Store) LoadSelectedOutput(context.Context, model.Auth, model.WorkEpoch) (model.SelectedOutput, error) {
	return model.SelectedOutput{}, errNotImplemented
}
func (s *Store) LedgerTotals(context.Context, model.Auth, string) (model.LedgerTotals, error) {
	return model.LedgerTotals{}, errNotImplemented
}
func (s *Store) ReconcileLedger(context.Context, model.Auth, model.ReconcileRequest) (model.ReconcileResult, error) {
	return model.ReconcileResult{}, errNotImplemented
}
func (s *Store) LoadWork(context.Context, model.Auth, string) (storage.WorkDetail, error) {
	return storage.WorkDetail{}, errNotImplemented
}
func (s *Store) ListUnfinished(context.Context, model.Auth, string) ([]string, error) {
	return nil, errNotImplemented
}
func (s *Store) RecoverExpired(context.Context, model.Auth) (int, error) {
	return 0, errNotImplemented
}
