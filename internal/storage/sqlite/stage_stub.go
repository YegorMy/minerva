package sqlite

// RED PHASE of P2.2a: signatures only. Replaced by the implementation in the next commit.

import (
	"context"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var (
	_ storage.SourceManifestReader = (*Store)(nil)
	_ storage.SourceObserver       = (*Store)(nil)
	_ storage.TimeBindingStore     = (*Store)(nil)
	_ storage.CaptureStore         = (*Store)(nil)
)

var errStageStub = errors.New("p2.2a: not implemented")

func (s *Store) ListConversationProbes(ctx context.Context, auth model.Auth, space string, cur string, limit int) ([]model.ConversationProbe, string, error) {
	return nil, "", errStageStub
}
func (s *Store) ReadManifest(ctx context.Context, auth model.Auth, space, conversationID string) (model.SourceManifest, model.ReadStatus, error) {
	return model.SourceManifest{}, model.ReadUnavailable, errStageStub
}
func (s *Store) ReadSlice(ctx context.Context, auth model.Auth, sl model.WindowSlice) ([]byte, error) {
	return nil, errStageStub
}
func (s *Store) ScanProbes(ctx context.Context, auth model.Auth, space string, lim model.ProbeScanLimits) (model.ProbeScan, error) {
	return model.ProbeScan{}, errStageStub
}
func (s *Store) DiffProbes(ctx context.Context, auth model.Auth, space string, scan model.ProbeScan) (model.ScanDiff, error) {
	return model.ScanDiff{}, errStageStub
}
func (s *Store) ReadObservation(ctx context.Context, auth model.Auth, space, conversationID string) (model.Observation, error) {
	return model.Observation{}, errStageStub
}
func (s *Store) CorrectionsAffecting(ctx context.Context, auth model.Auth, space string, sources []model.GuardSource) ([]string, error) {
	return nil, errStageStub
}
func (s *Store) PutTimeBinding(ctx context.Context, auth model.Auth, space string, b model.TimeBinding) (string, error) {
	return "", errStageStub
}
func (s *Store) EffectiveTimeBinding(ctx context.Context, auth model.Auth, space, provider, origin, conversationID string) (model.TimeBinding, string, error) {
	return model.TimeBinding{}, "", errStageStub
}
func (s *Store) CaptureWindow(ctx context.Context, auth model.Auth, jobID string, c model.WindowCapture) (model.CaptureRef, error) {
	return model.CaptureRef{}, errStageStub
}
func (s *Store) LoadCapture(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowCapture, error) {
	return model.WindowCapture{}, errStageStub
}
func (s *Store) RecheckCapture(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.CaptureCheck, error) {
	return model.CaptureCheck{}, errStageStub
}
