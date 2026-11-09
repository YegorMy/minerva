package storage

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aluna/minerva/model"
)

var errFake = errors.New("fake")

// fakeExtraction only proves the declared signatures compile against model types.
type fakeExtraction struct{}

var (
	_ SourceManifestReader = fakeExtraction{}
	_ ExtractionStore      = fakeExtraction{}
	_ GuardedApplier       = fakeExtraction{}
)

func (fakeExtraction) ListConversationProbes(context.Context, model.Auth, string, string, int) ([]model.ConversationProbe, string, error) {
	return nil, "", errFake
}
func (fakeExtraction) ReadManifest(context.Context, model.Auth, string, string) (model.SourceManifest, model.ReadStatus, error) {
	return model.SourceManifest{}, model.ReadUnavailable, errFake
}
func (fakeExtraction) ReadSlice(context.Context, model.Auth, model.WindowSlice) ([]byte, error) {
	return nil, errFake
}
func (fakeExtraction) CreateJob(context.Context, model.Auth, model.JobSpec) (model.JobRecord, error) {
	return model.JobRecord{}, errFake
}
func (fakeExtraction) AcquireLease(context.Context, model.Auth, string, string, time.Duration) error {
	return errFake
}
func (fakeExtraction) RecordObserved(context.Context, model.Auth, model.SourceManifest, int64) (model.ConversationProgress, error) {
	return model.ConversationProgress{}, errFake
}
func (fakeExtraction) MarkSourceStatus(context.Context, model.Auth, string, string, model.ReadStatus, model.ReasonCode, int64) error {
	return errFake
}
func (fakeExtraction) EnsureWork(context.Context, model.Auth, string, model.WorkSpec) (model.WorkRecord, bool, error) {
	return model.WorkRecord{}, false, errFake
}
func (fakeExtraction) AdmitAndClaim(context.Context, model.Auth, string, model.AdmitRequest) (model.Claim, error) {
	return model.Claim{}, errFake
}
func (fakeExtraction) FinishAttempt(context.Context, model.Auth, model.AttemptResult, model.ClaimToken) error {
	return errFake
}
func (fakeExtraction) SelectOutput(context.Context, model.Auth, model.WorkEpoch, string, string, model.ClaimToken) (bool, error) {
	return false, errFake
}
func (fakeExtraction) NewEpoch(context.Context, model.Auth, string, model.ReasonCode, string) (model.WorkEpoch, error) {
	return model.WorkEpoch{}, errFake
}
func (fakeExtraction) PutArtifact(context.Context, model.Auth, model.ArtifactBlob, model.ArtifactRoot) error {
	return errFake
}
func (fakeExtraction) RecordApplyIntent(context.Context, model.Auth, model.ApplyRecord) error {
	return errFake
}
func (fakeExtraction) ClaimApply(context.Context, model.Auth, string, string, time.Duration) (model.ApplyFence, error) {
	return model.ApplyFence{}, errFake
}
func (fakeExtraction) RecordApplyOutcome(context.Context, model.Auth, string, model.ApplyOutcome) error {
	return errFake
}
func (fakeExtraction) Progress(context.Context, model.Auth, string, string) (model.ConversationProgress, error) {
	return model.ConversationProgress{}, errFake
}
func (fakeExtraction) Ownership(context.Context, model.Auth, string, string) (model.OwnershipManifest, error) {
	return model.OwnershipManifest{}, errFake
}
func (fakeExtraction) LoadSelectedOutput(context.Context, model.Auth, model.WorkEpoch) (model.SelectedOutput, error) {
	return model.SelectedOutput{}, errFake
}
func (fakeExtraction) LoadApply(context.Context, model.Auth, string) (model.ApplyRecord, model.ApplyPlan, error) {
	return model.ApplyRecord{}, model.ApplyPlan{}, errFake
}
func (fakeExtraction) ReadArtifact(context.Context, model.Auth, string, model.ArtifactRoot) ([]byte, error) {
	return nil, errFake
}
func (fakeExtraction) LedgerTotals(context.Context, model.Auth, string) (model.LedgerTotals, error) {
	return model.LedgerTotals{}, errFake
}
func (fakeExtraction) ReconcileLedger(context.Context, model.Auth, model.ReconcileRequest) (model.ReconcileResult, error) {
	return model.ReconcileResult{}, errFake
}
func (fakeExtraction) ApplyGuarded(context.Context, model.Auth, string, model.ApplyFence) (model.GuardedApplyResult, error) {
	return model.GuardedApplyResult{}, errFake
}

// storage speaks model types only: no extraction, no experiments, no runner (test 46).
func TestStorageImportGraph(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(err)
	}
	for _, f := range files {
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if strings.HasPrefix(p, "aluna/minerva/extraction") || strings.Contains(p, "/experiments") {
				t.Errorf("%s imports %s", f, p)
			}
		}
	}
}

func TestLoadSelectedOutputReturnsModelEnvelope(t *testing.T) {
	var s ExtractionStore = fakeExtraction{}
	out, err := s.LoadSelectedOutput(context.Background(), model.Auth{}, model.WorkEpoch{})
	if !errors.Is(err, errFake) || out.Bytes != nil {
		t.Fatal("fake behaviour changed")
	}
	var _ model.SelectedOutput = out // the envelope type lives in model
}
