package sqlite

// Fixtures for the P2.1 jobs-core vectors J01-J18 (RFC-014-p2-1-acceptance-sol.md). Synthetic
// data only: a SQLite file in a temp dir, a second independent *sql.DB handle to it, two
// principals/spaces, events a/e1 and a/e2 with recognisable test strings. No Runner, no network.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

var (
	pa = model.Auth{Principal: "pa", Spaces: []string{"a"}, Writable: true}
	pb = model.Auth{Principal: "pb", Spaces: []string{"b"}, Writable: true}
)

var errBoom = errors.New("injected fault")

func testProfile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "m", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}
}

func testConfig(variant string) model.ExtractionConfig {
	p := testProfile()
	return model.ExtractionConfig{
		Version: model.ConfigVersion, PromptSHA256: hexSHA("prompt" + variant), SchemaSHA256: hexSHA("schema"), OutputSchemaVer: "extraction-output/1",
		RunnerProfile: p, RunnerProfileID: model.RunnerProfileDigest(p), SegmentationSpec: hexSHA("spec"), SegmentBytes: 16384,
		WireFormat: model.WireFormatVersion, VisibleParts: model.VisiblePartsVersion, MappingVersion: model.MappingVersion, ResolverVersion: model.ResolverVersion,
		ApplyPolicy: model.ApplyPolicyVersion, TimePolicy: model.TimePolicyVersion, SourceNamespace: "p2-test",
	}
}

func subBudget(calls int64, perWork int) model.BudgetLimits {
	return model.BudgetLimits{Mode: model.BudgetSubscription, MaxCalls: model.Cap(calls), MaxCallsPerWork: perWork}
}
func metBudget(capPico int64, perWork int) model.BudgetLimits {
	return model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(capPico), MaxCallsPerWork: perWork}
}

func spaceOf(a model.Auth) string { return a.Spaces[0] }

func jspec(a model.Auth, ledger string, b model.BudgetLimits) model.JobSpec {
	cfg := testConfig("")
	js := model.JobSpec{SpaceID: spaceOf(a), Principal: a.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: []string{"conv-" + spaceOf(a)}, LedgerID: ledger, Budget: b}
	if b.Mode == model.BudgetMetered {
		js.PriceTableID = "price-table-1"
	}
	return js
}

// jfx is the J-vector fixture.
type jfx struct {
	*fx
	t  *testing.T
	h2 *Store
}

func newJFX(t *testing.T) *jfx {
	t.Helper()
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"E1 recognisable text alpha"}})
	f.imp("a", "art2", map[string][]string{"e2": {"E2 recognisable text beta"}})
	f.imp("b", "artb", map[string][]string{"e9": {"E9 other space"}})
	j := &jfx{fx: f, t: t}
	return j
}

// handle opens an independent second database handle to the same file (no second flock: the
// first Store owns the data-directory lock; this models a second process-level connection).
func (j *jfx) handle() *Store {
	j.t.Helper()
	path := filepath.Join(j.root, "minerva.db")
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_pragma=secure_delete(1)")
	if err != nil {
		j.t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, root: j.root, blobs: j.s.blobs, gate: j.s.gate}
	j.t.Cleanup(func() { db.Close() })
	return s
}

func (j *jfx) count(q string, args ...any) int {
	j.t.Helper()
	var n int
	if err := j.s.db.QueryRowContext(j.ctx, q, args...).Scan(&n); err != nil {
		j.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (j *jfx) str(q string, args ...any) string {
	j.t.Helper()
	var v sql.NullString
	if err := j.s.db.QueryRowContext(j.ctx, q, args...).Scan(&v); err != nil {
		j.t.Fatalf("%s: %v", q, err)
	}
	return v.String
}

func (j *jfx) exec(q string, args ...any) {
	j.t.Helper()
	if _, err := j.s.db.ExecContext(j.ctx, q, args...); err != nil {
		j.t.Fatalf("%s: %v", q, err)
	}
}

// expire makes a job lease expired (setup SQL; no sleeping).
func (j *jfx) expire(jobID string) {
	j.t.Helper()
	j.exec("UPDATE extraction_jobs SET lease_expires_at=? WHERE id=?", "2000-01-01T00:00:00.000000000Z", jobID)
}

// job creates a job on handle h and acquires a one-hour lease for it.
func (j *jfx) job(h *Store, a model.Auth, ledger string, b model.BudgetLimits) model.JobRecord {
	j.t.Helper()
	rec, err := h.CreateJob(j.ctx, a, jspec(a, ledger, b))
	if err != nil {
		j.t.Fatalf("CreateJob: %v", err)
	}
	if _, err := h.AcquireProcessingLease(j.ctx, a, rec.ID, "owner-"+rec.ID, time.Hour); err != nil {
		j.t.Fatalf("AcquireProcessingLease: %v", err)
	}
	return rec
}

func wspec(rec model.JobRecord, n int) model.WorkSpec {
	wk := model.WindowKey(hexSHA(fmt.Sprintf("window-%d", n)))
	return model.WorkSpec{WorkKey: model.WorkKey(rec.SpaceID, rec.Principal, "conv-"+rec.SpaceID, wk, rec.ConfigID), SpaceID: rec.SpaceID, Principal: rec.Principal,
		ConversationID: "conv-" + rec.SpaceID, WindowKey: wk, ConfigID: rec.ConfigID, Ordinal: n}
}

func (j *jfx) work(h *Store, a model.Auth, rec model.JobRecord, n int) model.WorkEpoch {
	j.t.Helper()
	w, _, err := h.EnsureWork(j.ctx, a, rec.ID, wspec(rec, n))
	if err != nil {
		j.t.Fatalf("EnsureWork: %v", err)
	}
	return model.WorkEpoch{WorkKey: w.WorkKey, Epoch: w.CurrentEpoch}
}

func guardFor(rec model.JobRecord, we model.WorkEpoch, events ...string) model.JobGuard {
	g := model.JobGuard{SpaceID: rec.SpaceID, Principal: rec.Principal, ConversationID: "conv-" + rec.SpaceID, WorkKey: we.WorkKey, Epoch: we.Epoch,
		SourceDigest: hexSHA("sd"), WindowSetDigest: hexSHA("wsd"), WindowKey: model.WindowKey(hexSHA("wk")), ProbeSHA256: hexSHA("probe"), ActiveLeaf: "leaf"}
	for _, e := range events {
		g.Sources = append(g.Sources, model.GuardSource{EventID: e, Revision: 1, PartSHA256: []string{hexSHA("part-" + e)}})
	}
	return g
}

func (j *jfx) admitReq(rec model.JobRecord, we model.WorkEpoch, attempt string, reserve int64) model.AdmitRequest {
	return model.AdmitRequest{WorkEpoch: we, AttemptID: attempt, Fingerprint: "fp-1", ReservePicoUSD: reserve, Guard: guardFor(rec, we, rec.SpaceID+"/e1", rec.SpaceID+"/e2")}
}

func (j *jfx) claim(h *Store, a model.Auth, rec model.JobRecord, we model.WorkEpoch, attempt string, reserve int64) (model.Claim, error) {
	return h.AdmitAndClaimFenced(j.ctx, a, processingFence(j.t, h, rec.ID), j.admitReq(rec, we, attempt, reserve))
}

func (j *jfx) mustClaim(h *Store, a model.Auth, rec model.JobRecord, we model.WorkEpoch, attempt string, reserve int64) model.Claim {
	j.t.Helper()
	c, err := j.claim(h, a, rec, we, attempt, reserve)
	if err != nil {
		j.t.Fatalf("AdmitAndClaim %s: %v", attempt, err)
	}
	return c
}

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func okResult(attempt string, payload []byte, cost int64) model.AttemptResult {
	c := cost
	return model.AttemptResult{AttemptID: attempt, Status: "ok", OutputSHA: shaOf(payload), Cost: &c}
}

func costResult(attempt, status string, cost int64) model.AttemptResult {
	c := cost
	return model.AttemptResult{AttemptID: attempt, Status: status, Cost: &c}
}

func totals(t *testing.T, j *jfx, h *Store, a model.Auth, ledger string) model.LedgerTotals {
	t.Helper()
	lt, err := h.LedgerTotals(j.ctx, a, ledger)
	if err != nil {
		t.Fatalf("LedgerTotals: %v", err)
	}
	return lt
}

func wantReason(t *testing.T, err, class error, reason model.ReasonCode) {
	t.Helper()
	if !errors.Is(err, class) {
		t.Fatalf("want class %v, got %v", class, err)
	}
	if reason != "" && model.ReasonOf(err) != reason {
		t.Fatalf("want reason %q, got %q (%v)", reason, model.ReasonOf(err), err)
	}
}

// race runs fns concurrently after a barrier and returns their errors.
func race(fns ...func() error) []error {
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, len(fns))
	for i, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = fn()
		}()
	}
	close(start)
	wg.Wait()
	return errs
}

func openRaw(t *testing.T, root string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// processingFence reads fixture state without acquiring or renewing a lease.
func processingFence(t *testing.T, h *Store, jobID string) model.ProcessingFence {
	t.Helper()
	f := model.ProcessingFence{JobID: jobID}
	if err := h.db.QueryRow("SELECT lease_owner,lease_term FROM extraction_jobs WHERE id=?", jobID).Scan(&f.Owner, &f.LeaseTerm); err != nil {
		t.Fatal(err)
	}
	return f
}
