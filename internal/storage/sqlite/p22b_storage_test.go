package sqlite

// RFC-014 P2.2b-b1 (storage) RED vectors: processing fence, immutable mapping, window outcomes and
// the unknown-with-cost accounting delta. Real SQLite in t.TempDir(), fakes only (no Runner, no
// network). Spec: RFC-014-p2-2b-types.md section 5 (overrides 1-2), -decisions.md B1/B4,
// -defaults-sol.md "Узкие векторы" rows B1 and B4, RFC-014-p2-2-acceptance-sol.md E09-E15 (storage part).
//
// Time is controlled by expiring the job lease in SQL (no sleeps), as in the J vectors. A lost
// reply is injected with the Store.faultAfterCommit seam; tests match the transaction op by
// strings.Contains(op, "mapping") / "accept", so the implementation should name its ops accordingly.
//
// vector                                                        -> test
//
//	B1 migration 008 registered, lease_term column, new tables    TestP22b_B1_Migration008
//	B1 MapperID = digest(MappingVersion,ResolverVersion,TimePolicy) TestP22b_B1_MapperIDDerivation
//	B1/E14 acquire -> expiry -> same-owner re-acquire bumps term,
//	    old fence RenewLease lease_lost, live same-owner refused  TestP22b_B1_FenceLeaseTermLifecycle
//	B1/E14 two handles race for an expired lease                  TestP22b_B1_ConcurrentTakeoverHasOneWinner
//	B1/E14 same job taken over, A cannot publish, B resumes
//	    from the selected output without a new attempt            TestP22b_B1_SameJobTakeoverBlocksStalePublication
//	B1/E14 old fence RecordMapping / RejectAccepted: fence_lost,
//	    no durable change (same-owner re-acquire)                 TestP22b_B1_OldFenceWritesNothing
//	E07 LoadJob: pins, authorization, no owner secret             TestP22b_E07_LoadJobPinsAndAuthorization
//	E10 RecordMapping replay ok (auth+fence rechecked), different
//	    result same key -> ErrConflict                            TestP22b_E10_RecordMappingReplayAndConflict
//	E10/B1 other MapperID with old ConfigID -> config_mismatch,
//	    output sha / body sha / unselected / foreign refused      TestP22b_E10_RecordMappingRefusals
//	E10 empty / all_rejected / partial / mapped distinguishable,
//	    work.state, nothing applied                               TestP22b_E10_OutcomeClassesAreDistinguishable
//	E09 failed / unknown / cancelled / in-flight / none classes   TestP22b_E09_NonOutputOutcomeClasses
//	E09 schema-invalid after durable accept: rejected, selected
//	    empty, spend kept, replay idempotent                      TestP22b_E09_RejectAcceptedKeepsSpendAndIsIdempotent
//	E09 duplicate local_id output paid, never selected            TestP22b_E09_DuplicateLocalIDPaidNeverSelected
//	E11 ListUnmapped: accepted/selected epochs lacking outcome    TestP22b_E11_ListUnmapped
//	E11/B1 Currency not in the record digest: correction after a
//	    commit-lost replay does not conflict                      TestP22b_E11_CurrencyIsNotInTheRecordDigest
//	E15/E16 deleted body is Unavailable, never Empty; revoked
//	    access is denied; foreign principal sees nothing          TestP22b_E15_UnavailableAndDeniedAreNeverEmpty
//	B4/E13 unknown + known cost C: C once, reserve R held (fresh) TestP22b_B4_FreshUnknownWithCostBooksOnceAndHoldsReserve
//	B4/E14 same after RecoverExpired (late path)                  TestP22b_B4_LateUnknownWithCostBooksOnceAndHoldsReserve
//	B4 Reconcile known_cost F / no_call / still_unknown           TestP22b_B4_ReconcileTotalsFNotCPlusF
//	B4/E13 lost Accept reply + repeat (pending finalize)          TestP22b_B4_LostReplyRepeatBooksNothingTwice
//	B4/E13 booking uses the job's pinned price table              TestP22b_B4_BookingUsesPinnedPriceTable
//	(PriceTableID mismatch refusal of PendingFinalize is an Executor check against LoadJob: b2.)

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

const pastTS = "2000-01-01T00:00:00.000000000Z"

// ------------------------------------------------------------------ fixture

type pfx struct{ *sfx }

func newPFX(t *testing.T) *pfx { return &pfx{newSFX(t)} }

// handle opens an independent second database handle to the same file.
func (f *pfx) handle() *Store {
	f.t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(f.root, "minerva.db")}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_pragma=secure_delete(1)")
	if err != nil {
		f.t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, root: f.root, blobs: f.s.blobs, gate: f.s.gate}
	f.t.Cleanup(func() { db.Close() })
	return s
}

func (f *pfx) expire(jobID string) {
	f.t.Helper()
	f.exec("UPDATE extraction_jobs SET lease_expires_at=? WHERE id=?", pastTS, jobID)
}

// tryCount counts rows; a table the stub schema does not have yet counts as zero rows.
func (f *pfx) tryCount(q string, args ...any) int {
	var n int
	if err := f.s.db.QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
		return 0
	}
	return n
}

func wantFence(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil || model.ReasonOf(err) != model.ReasonFenceLost {
		t.Fatalf("%s: want fence_lost, got %v (reason %q)", what, err, model.ReasonOf(err))
	}
}

func wantLeaseLost(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil || model.ReasonOf(err) != model.ReasonLeaseLost {
		t.Fatalf("%s: want lease_lost, got %v (reason %q)", what, err, model.ReasonOf(err))
	}
}

// pjob is one job with a processing lease over the several windows of conversation sc.
type pjob struct {
	f     *pfx
	cr    cutResult
	cfg   model.ExtractionConfig
	rec   model.JobRecord
	fence model.ProcessingFence
	seq   int
}

func (f *pfx) newPJob(owner string) *pjob {
	f.t.Helper()
	if _, err := f.s.PutTimeBinding(f.ctx, owner0, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}); err != nil {
		f.t.Fatalf("PutTimeBinding: %v", err)
	}
	cr := f.cutWindows(pa, "a", "sc", segBytes)
	if len(cr.Windows) < 6 {
		f.t.Fatalf("fixture needs several windows, got %d", len(cr.Windows))
	}
	cfg := stageConfig(cr.M.TimeBindingSHA256, segBytes)
	f.n++
	spec := model.JobSpec{SpaceID: "a", Principal: pa.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: []string{"sc"}, LedgerID: fmt.Sprintf("pledger-%d", f.n), Budget: subBudget(100, 3)}
	rec, err := f.s.CreateJob(f.ctx, pa, spec)
	if err != nil {
		f.t.Fatalf("CreateJob: %v", err)
	}
	j := &pjob{f: f, cr: cr, cfg: cfg, rec: rec}
	j.fence, err = f.s.AcquireProcessingLease(f.ctx, pa, rec.ID, owner, time.Hour)
	if err != nil {
		f.t.Fatalf("AcquireProcessingLease: %v", err)
	}
	return j
}

var owner0 = owner

// pwin is one window of the job at some stage of its life.
type pwin struct {
	j       *pjob
	we      model.WorkEpoch
	ref     model.CaptureRef
	attempt string
	claim   model.Claim
	payload []byte
	sha     string
}

// admitted: work + capture + admission (an intent attempt).
func (j *pjob) admitted(i int) *pwin {
	j.f.t.Helper()
	w := &pwin{j: j}
	w.we = j.f.newWork(pa, j.rec, "sc", j.cr.Windows[i])
	req := j.f.capReq(pa, j.rec, w.we, j.cr, i, "sc")
	var err error
	if w.ref, err = j.f.s.CaptureWindow(j.f.ctx, pa, j.rec.ID, req); err != nil {
		j.f.t.Fatalf("CaptureWindow %d: %v", i, err)
	}
	j.seq++
	w.attempt = fmt.Sprintf("%s-att-%d-%d", j.rec.ID, i, j.seq)
	w.claim, err = j.f.s.AdmitAndClaimFenced(j.f.ctx, pa, j.fence, model.AdmitRequest{WorkEpoch: w.we, AttemptID: w.attempt, Fingerprint: "fp-1", Guard: w.ref.Guard})
	if err != nil {
		j.f.t.Fatalf("AdmitAndClaim %d: %v", i, err)
	}
	w.payload = []byte(fmt.Sprintf(`{"schema":"extraction-output/1","window":%d,"items":[]}`, i))
	w.sha = shaOf(w.payload)
	return w
}

// accepted: durable Accept, not selected.
func (j *pjob) accepted(i int) *pwin {
	j.f.t.Helper()
	w := j.admitted(i)
	out, err := j.f.s.AcceptAttemptResult(j.f.ctx, pa, okResult(w.attempt, w.payload, 0), w.payload, w.claim.Token)
	if err != nil || !out.Accepted {
		j.f.t.Fatalf("AcceptAttemptResult %d: %+v %v", i, out, err)
	}
	return w
}

// selected: accepted and selected.
func (j *pjob) selected(i int) *pwin {
	j.f.t.Helper()
	w := j.accepted(i)
	if sel, err := j.f.s.SelectOutput(j.f.ctx, pa, w.we, w.attempt, w.sha, w.claim.Token); err != nil || !sel {
		j.f.t.Fatalf("SelectOutput %d: %v %v", i, sel, err)
	}
	return w
}

// body builds a real, internally consistent MappingBody: accepted items first (acc), then
// rejected ones (rej); tag only changes the local ids so different tags hash differently.
func (w *pwin) body(tag string, total, acc, rej int) []byte {
	w.j.f.t.Helper()
	b := model.MappingBody{Version: model.MappingBodyVersion, Outcome: model.MappingMapped}
	switch {
	case total == 0:
		b.Outcome = model.MappingEmpty
	case acc == 0:
		b.Outcome = model.MappingAllRejected
	}
	for i := 0; i < acc; i++ {
		id := fmt.Sprintf("%s-a%d", tag, i)
		b.Members = append(b.Members, model.MappingMember{Member: model.PlanMember{Key: model.MemberKey{WorkKey: w.we.WorkKey, Epoch: w.we.Epoch, Kind: "write", Local: id}}})
		b.Dispositions = append(b.Dispositions, model.MappingDisposition{LocalID: id})
	}
	for i := 0; i < rej; i++ {
		b.Dispositions = append(b.Dispositions, model.MappingDisposition{LocalID: fmt.Sprintf("%s-r%d", tag, i), Rejected: true, Reason: model.ReasonEvidenceUnresolved, Cause: model.ReasonQuoteNotFound})
	}
	raw, err := model.EncodeMappingBody(b)
	if err != nil {
		w.j.f.t.Fatalf("fixture body: %v", err)
	}
	return raw
}

// mapping builds an immutable record for the selected output of w; the metadata is the one
// derived from the body (the arguments describe the intended shape and are checked against it).
func (w *pwin) mapping(outcome string, total, accepted, rejected int, body []byte) model.MappingRecord {
	r := model.MappingRecord{WorkEpoch: w.we, OutputSHA256: w.sha, MapperID: w.j.cfg.MapperID(), ConfigID: w.j.rec.ConfigID, BodySHA256: shaOf(body),
		Outcome: outcome, ItemsTotal: total, ItemsAccepted: accepted, ItemsRejected: rejected}
	if b, err := model.DecodeMappingBody(body); err == nil {
		if m, err := b.Meta(); err == nil {
			r.Counts, r.EvidenceCauses = m.Counts, m.EvidenceCauses
			if len(r.Counts) == 0 {
				r.Counts = nil
			}
			if len(r.EvidenceCauses) == 0 {
				r.EvidenceCauses = nil
			}
		}
	}
	return r
}

func (w *pwin) mustMap(outcome string, total, accepted, rejected int) (model.MappingRecord, []byte) {
	w.j.f.t.Helper()
	b := w.body(outcome, total, accepted, rejected)
	r := w.mapping(outcome, total, accepted, rejected, b)
	if err := w.j.f.s.RecordMapping(w.j.f.ctx, pa, r, b, w.j.fence); err != nil {
		w.j.f.t.Fatalf("RecordMapping %s: %v", outcome, err)
	}
	return r, b
}

func (w *pwin) invalid(cause model.ReasonCode) model.SchemaInvalid {
	return model.SchemaInvalid{WorkEpoch: w.we, AttemptID: w.attempt, OutputSHA256: w.sha, Reason: model.ReasonSchemaInvalid, Cause: cause}
}

func (f *pfx) outcome(we model.WorkEpoch) model.WindowOutcome {
	f.t.Helper()
	o, err := f.s.LoadOutcome(f.ctx, pa, we)
	if err != nil {
		f.t.Fatalf("LoadOutcome: %v", err)
	}
	return o
}

func (f *pfx) wantClass(we model.WorkEpoch, c model.OutcomeClass) model.WindowOutcome {
	f.t.Helper()
	o := f.outcome(we)
	if o.Class != c {
		f.t.Fatalf("class %q, want %q (%+v)", o.Class, c, o)
	}
	return o
}

func (f *pfx) workState(we model.WorkEpoch) (model.WorkState, model.ReasonCode) {
	f.t.Helper()
	d, err := f.s.LoadWork(f.ctx, pa, we.WorkKey)
	if err != nil {
		f.t.Fatalf("LoadWork: %v", err)
	}
	return d.Work.State, d.Work.Reason
}

// ------------------------------------------------------------------ migration, MapperID, LoadJob

func TestP22b_B1_Migration008(t *testing.T) {
	f := newPFX(t)
	if migrations.Version < 8 || len(migrations.Ordered) != migrations.Version {
		t.Fatalf("version %d, %d migrations: 008 must be registered", migrations.Version, len(migrations.Ordered))
	}
	var v int
	if err := f.s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != migrations.Version {
		t.Fatalf("user_version %d (%v)", v, err)
	}
	if f.count("SELECT count(*) FROM pragma_table_info('extraction_jobs') WHERE name='lease_term'") != 1 {
		t.Fatal("extraction_jobs.lease_term missing")
	}
	for _, tbl := range []string{"extraction_mappings", "extraction_window_outcomes"} {
		if f.count("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", tbl) != 1 {
			t.Fatalf("table %s missing", tbl)
		}
	}
	if f.count("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='extraction_pending_finalize'") != 0 {
		t.Fatal("pending finalize is in-memory only: no table")
	}
}

func TestP22b_B1_MapperIDDerivation(t *testing.T) {
	cfg := testConfig("")
	id := cfg.MapperID()
	if id == "" || id != testConfig("").MapperID() {
		t.Fatalf("MapperID must be a stable non-empty digest, got %q", id)
	}
	for name, mod := range map[string]func(*model.ExtractionConfig){
		"mapping_version":  func(c *model.ExtractionConfig) { c.MappingVersion = "extraction-mapping/2" },
		"resolver_version": func(c *model.ExtractionConfig) { c.ResolverVersion = "quote-resolver/3" },
		"time_policy":      func(c *model.ExtractionConfig) { c.TimePolicy = "time-policy/9" },
	} {
		c := testConfig("")
		mod(&c)
		if c.MapperID() == id {
			t.Errorf("MapperID ignores %s", name)
		}
	}
	for name, mod := range map[string]func(*model.ExtractionConfig){
		"prompt": func(c *model.ExtractionConfig) { c.PromptSHA256 = hexSHA("another prompt") },
		"schema": func(c *model.ExtractionConfig) { c.SchemaSHA256 = hexSHA("another schema") },
	} {
		c := testConfig("")
		mod(&c)
		if c.MapperID() != id {
			t.Errorf("MapperID depends on %s", name)
		}
	}
	// no new field: the config identity of existing work is unchanged
	if testConfig("").ID() == "" {
		t.Fatal("ConfigID")
	}
}

func TestP22b_E07_LoadJobPinsAndAuthorization(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	got, err := f.s.LoadJob(f.ctx, pa, j.rec.ID)
	if err != nil {
		t.Fatalf("LoadJob: %v", err)
	}
	if got.ID != j.rec.ID || got.ConfigID != j.cfg.ID() || got.Config.ID() != j.cfg.ID() || got.LedgerID != j.rec.LedgerID ||
		got.PriceTableID != j.rec.PriceTableID || got.Budget.Mode != model.BudgetSubscription || got.Budget.MaxCallsPerWork != 3 ||
		len(got.Scope) != 1 || got.Scope[0] != "sc" || got.SpaceID != "a" || got.Principal != pa.Principal {
		t.Fatalf("pins lost: %+v", got)
	}
	if got.LeaseOwner != "" {
		t.Fatalf("LoadJob exposes the lease owner %q", got.LeaseOwner)
	}
	if _, err := f.s.LoadJob(f.ctx, pb, j.rec.ID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	if _, err := f.s.LoadJob(f.ctx, pa, "xjob-missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing job: %v", err)
	}
}

// ------------------------------------------------------------------ B1 fence

func TestP22b_B1_FenceLeaseTermLifecycle(t *testing.T) {
	f := newPFX(t)
	rec, err := f.s.CreateJob(f.ctx, pa, jspec(pa, "pledger-fence", subBudget(100, 3)))
	if err != nil {
		t.Fatal(err)
	}
	id, h := rec.ID, time.Hour
	if _, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "", h); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("empty owner: %v", err)
	}
	if _, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", 0); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("zero ttl: %v", err)
	}
	if _, err := f.s.AcquireProcessingLease(f.ctx, pb, id, "A", h); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	fa, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", h)
	if err != nil || fa.JobID != id || fa.Owner != "A" || fa.LeaseTerm < 1 {
		t.Fatalf("first acquire: %+v %v", fa, err)
	}
	// a live lease is never silently renewed by acquire: not by the same owner string, not by another
	if _, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", h); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("live lease, same owner: %v", err)
	}
	if _, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "B", h); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("live lease, other owner: %v", err)
	}
	if err := f.s.RenewLease(f.ctx, pa, fa, h); err != nil {
		t.Fatalf("renew of the live lease: %v", err)
	}
	if err := f.s.RenewLease(f.ctx, pb, fa, h); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal renew: %v", err)
	}
	// expiry: renew never resurrects an expired lease
	f.expire(id)
	wantLeaseLost(t, f.s.RenewLease(f.ctx, pa, fa, h), "renew after expiry")
	wantLeaseLost(t, f.s.RenewLease(f.ctx, pa, fa, h), "renew after expiry, again (still no resurrection)")
	// the same owner string re-acquires an expired lease: a NEW term (renew above did not change it)
	fa2, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", h)
	if err != nil || fa2.LeaseTerm != fa.LeaseTerm+1 || fa2.Owner != "A" || fa2.JobID != id {
		t.Fatalf("re-acquire: %+v after %+v: %v", fa2, fa, err)
	}
	wantLeaseLost(t, f.s.RenewLease(f.ctx, pa, fa, h), "old fence, same owner string, lease live again")
	if err := f.s.RenewLease(f.ctx, pa, fa2, h); err != nil {
		t.Fatalf("renew with the current fence: %v", err)
	}
	// renew does not change the term
	f.expire(id)
	fa3, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", h)
	if err != nil || fa3.LeaseTerm != fa2.LeaseTerm+1 {
		t.Fatalf("term after renew+expiry: %+v after %+v: %v", fa3, fa2, err)
	}
	// the fenced acquisition honours the same rules: held lease refuses, takeover after expiry bumps the term
	f.expire(id)
	if _, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", h); err != nil {
		t.Fatalf("subsequent takeover: %v", err)
	}
	if _, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", h); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("lease held through the fenced API: %v", err)
	}
	wantLeaseLost(t, f.s.RenewLease(f.ctx, pa, fa3, h), "fence of a term replaced by the subsequent takeover")
	f.expire(id)
	fa4, err := f.s.AcquireProcessingLease(f.ctx, pa, id, "A", h)
	if err != nil || fa4.LeaseTerm != fa3.LeaseTerm+2 {
		t.Fatalf("subsequent takeover must also bump the term: %+v after %+v: %v", fa4, fa3, err)
	}
}

func TestP22b_B1_ConcurrentTakeoverHasOneWinner(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	h2 := f.handle()
	f.expire(j.rec.ID)
	var fb, fc model.ProcessingFence
	errs := race(
		func() (err error) { fb, err = f.s.AcquireProcessingLease(f.ctx, pa, j.rec.ID, "B", time.Hour); return },
		func() (err error) { fc, err = h2.AcquireProcessingLease(f.ctx, pa, j.rec.ID, "C", time.Hour); return },
	)
	wins := 0
	for _, e := range errs {
		if e == nil {
			wins++
		} else if !errors.Is(e, model.ErrConflict) {
			t.Fatalf("loser must be a conflict, got %v", e)
		}
	}
	if wins != 1 {
		t.Fatalf("%d winners (%v)", wins, errs)
	}
	win := fb
	if errs[0] != nil {
		win = fc
	}
	if win.LeaseTerm != j.fence.LeaseTerm+1 {
		t.Fatalf("winner term %d after %d", win.LeaseTerm, j.fence.LeaseTerm)
	}
	wantLeaseLost(t, f.s.RenewLease(f.ctx, pa, j.fence, time.Hour), "the previous term")
}

// B1 vector: A selected an output -> expiry -> B takes the SAME job -> A cannot publish; B reads the
// selected output and records the mapping with no new attempt.
func TestP22b_B1_SameJobTakeoverBlocksStalePublication(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	sel := j.selected(0)
	acc := j.accepted(1)
	h2 := f.handle()
	before := totals(t, &jfx{fx: f.fx, t: t}, f.s, pa, j.rec.LedgerID)
	attempts := f.count("SELECT count(*) FROM extraction_attempts WHERE job_id=?", j.rec.ID)

	f.expire(j.rec.ID)
	fb, err := h2.AcquireProcessingLease(f.ctx, pa, j.rec.ID, "B", time.Hour)
	if err != nil || fb.LeaseTerm <= j.fence.LeaseTerm {
		t.Fatalf("takeover: %+v %v", fb, err)
	}

	body := sel.body("mapped", 2, 2, 0)
	rec := sel.mapping("mapped", 2, 2, 0, body)
	wantFence(t, f.s.RecordMapping(f.ctx, pa, rec, body, j.fence), "stale RecordMapping")
	wantFence(t, f.s.RejectAccepted(f.ctx, pa, acc.invalid(model.ReasonItemDuplicateID), j.fence), "stale RejectAccepted")
	if n := f.tryCount("SELECT count(*) FROM extraction_mappings WHERE work_key=?", sel.we.WorkKey) + f.tryCount("SELECT count(*) FROM extraction_window_outcomes WHERE job_id=?", j.rec.ID); n != 0 {
		t.Fatalf("stale worker left %d durable rows", n)
	}
	if _, _, err := f.s.LoadMapping(f.ctx, pa, sel.we, sel.sha, j.cfg.MapperID()); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("mapping visible after refused publication: %v", err)
	}
	f.wantClass(sel.we, model.OutcomeSelected)
	if st, _ := f.workState(acc.we); st == model.WorkFailed {
		t.Fatal("stale RejectAccepted changed the work state")
	}

	// B continues from the durable state: same selected output, no new attempt, no new spend
	so, err := h2.LoadSelectedOutput(f.ctx, pa, sel.we)
	if err != nil || so.OutputSHA256 != sel.sha || !bytes.Equal(so.Bytes, sel.payload) {
		t.Fatalf("selected output: %+v %v", so, err)
	}
	if err := h2.RecordMapping(f.ctx, pa, rec, body, fb); err != nil {
		t.Fatalf("B RecordMapping: %v", err)
	}
	f.wantClass(sel.we, model.OutcomeMapped)
	if _, err := h2.ReclaimAcceptedFenced(f.ctx, pa, processingFence(t, h2, j.rec.ID), acc.we); err != nil {
		t.Fatalf("ReclaimAccepted: %v", err)
	}
	if err := h2.RejectAccepted(f.ctx, pa, acc.invalid(model.ReasonItemDuplicateID), fb); err != nil {
		t.Fatalf("B RejectAccepted: %v", err)
	}
	f.wantClass(acc.we, model.OutcomeSchemaInvalid)
	if n := f.count("SELECT count(*) FROM extraction_attempts WHERE job_id=?", j.rec.ID); n != attempts {
		t.Fatalf("attempts %d -> %d: B must not start an attempt", attempts, n)
	}
	if after := totals(t, &jfx{fx: f.fx, t: t}, f.s, pa, j.rec.LedgerID); after != before {
		t.Fatalf("ledger changed %+v -> %+v", before, after)
	}
}

func TestP22b_B1_OldFenceWritesNothing(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	sel := j.selected(0)
	acc := j.accepted(1)
	old := j.fence
	f.expire(j.rec.ID)
	nf, err := f.s.AcquireProcessingLease(f.ctx, pa, j.rec.ID, "A", time.Hour) // same owner string
	if err != nil || nf.LeaseTerm == old.LeaseTerm {
		t.Fatalf("re-acquire: %+v %v", nf, err)
	}
	body := sel.body("mapped", 1, 1, 0)
	rec := sel.mapping("mapped", 1, 1, 0, body)
	wantFence(t, f.s.RecordMapping(f.ctx, pa, rec, body, old), "RecordMapping with the old term")
	wantFence(t, f.s.RejectAccepted(f.ctx, pa, acc.invalid(model.ReasonItemDuplicateID), old), "RejectAccepted with the old term")
	forged := nf
	forged.LeaseTerm = nf.LeaseTerm + 7
	wantFence(t, f.s.RecordMapping(f.ctx, pa, rec, body, forged), "RecordMapping with a term from the future")
	other := nf
	other.JobID = "xjob-other"
	if err := f.s.RecordMapping(f.ctx, pa, rec, body, other); err == nil {
		t.Fatal("a fence of another job publishes")
	}
	f.wantClass(sel.we, model.OutcomeSelected)
	var accepted int
	f.s.db.QueryRow("SELECT accepted FROM extraction_attempts WHERE id=?", acc.attempt).Scan(&accepted)
	if accepted != 1 {
		t.Fatal("refused RejectAccepted rejected the attempt")
	}
	if n := f.tryCount("SELECT count(*) FROM extraction_mappings") + f.tryCount("SELECT count(*) FROM extraction_window_outcomes"); n != 0 {
		t.Fatalf("%d rows written under a lost fence", n)
	}
	// the current fence works
	if err := f.s.RecordMapping(f.ctx, pa, rec, body, nf); err != nil {
		t.Fatalf("current fence: %v", err)
	}
}

// ------------------------------------------------------------------ E10 mapping

func TestP22b_E10_RecordMappingReplayAndConflict(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.selected(0)
	rec, body := w.mustMap("mapped", 3, 2, 1)
	st1, why1 := f.workState(w.we)
	if st1 != model.WorkMapped {
		t.Fatalf("work state after mapping %s/%s", st1, why1)
	}
	if err := f.s.RecordMapping(f.ctx, pa, rec, body, j.fence); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if st2, why2 := f.workState(w.we); st2 != st1 || why2 != why1 {
		t.Fatalf("replay rewrote the work state %s/%s -> %s/%s", st1, why1, st2, why2)
	}
	// different results under the same key
	b2 := w.body("other", 3, 3, 0)
	r2 := w.mapping("mapped", 3, 3, 0, b2)
	if err := f.s.RecordMapping(f.ctx, pa, r2, b2, j.fence); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("other counts/body under the same key: %v", err)
	}
	b3 := w.body("third", 3, 2, 1) // same shape and metadata, another body
	r3 := w.mapping("mapped", 3, 2, 1, b3)
	if err := f.s.RecordMapping(f.ctx, pa, r3, b3, j.fence); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("same metadata, other body: %v", err)
	}
	r4 := rec
	r4.Counts = []model.ReasonCount{{Reason: model.ReasonQuoteAmbiguous, N: 1}}
	if err := f.s.RecordMapping(f.ctx, pa, r4, body, j.fence); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("metadata not derived from the body: %v", err)
	}
	if err := f.s.RecordMapping(f.ctx, pa, rec, w.body("elsewhere", 3, 2, 1), j.fence); err == nil {
		t.Fatal("a body that does not hash to the record's BodySHA256 was stored")
	}
	got, gotBody, err := f.s.LoadMapping(f.ctx, pa, w.we, w.sha, j.cfg.MapperID())
	if err != nil || jsonOf(got) != jsonOf(rec) || !bytes.Equal(gotBody, body) {
		t.Fatalf("stored mapping changed: %s vs %s (%v)", jsonOf(got), jsonOf(rec), err)
	}
	if _, _, err := f.s.LoadMapping(f.ctx, pb, w.we, w.sha, j.cfg.MapperID()); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal LoadMapping: %v", err)
	}
	// auth and fence are re-checked on replay
	if err := f.s.RecordMapping(f.ctx, pb, rec, body, j.fence); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("replay by a foreign principal: %v", err)
	}
	old := j.fence
	f.expire(j.rec.ID)
	nf, err := f.s.AcquireProcessingLease(f.ctx, pa, j.rec.ID, "B", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	wantFence(t, f.s.RecordMapping(f.ctx, pa, rec, body, old), "replay with a lost fence")
	if err := f.s.RecordMapping(f.ctx, pa, rec, body, nf); err != nil {
		t.Fatalf("replay by the new owner: %v", err)
	}
	if st3, why3 := f.workState(w.we); st3 != st1 || why3 != why1 {
		t.Fatalf("replay by the new owner rewrote the state: %s/%s", st3, why3)
	}
	if err := f.s.RecordMapping(f.ctx, pa, r2, b2, nf); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("conflict by the new owner: %v", err)
	}
}

func TestP22b_E10_RecordMappingRefusals(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.selected(0)
	unsel := j.accepted(1)
	body := w.body("mapped", 1, 1, 0)
	good := w.mapping("mapped", 1, 1, 0, body)

	other := j.cfg
	other.ResolverVersion = "quote-resolver/3"
	if other.MapperID() == j.cfg.MapperID() {
		t.Fatal("fixture: the changed resolver version must change MapperID")
	}
	r := good
	r.MapperID = other.MapperID() // another mapper under the old ConfigID
	err := f.s.RecordMapping(f.ctx, pa, r, body, j.fence)
	wantReason(t, err, model.ErrConflict, model.ReasonConfigMismatch)
	r = good
	r.ConfigID = other.ID() // another config than the work's
	err = f.s.RecordMapping(f.ctx, pa, r, body, j.fence)
	wantReason(t, err, model.ErrConflict, model.ReasonConfigMismatch)
	r = good
	r.OutputSHA256 = shaOf([]byte("not the selected output"))
	if err := f.s.RecordMapping(f.ctx, pa, r, body, j.fence); err == nil || !(errors.Is(err, model.ErrConflict) || errors.Is(err, model.ErrInvalid) || errors.Is(err, model.ErrStale)) {
		t.Fatalf("selected_output_sha mismatch: %v", err)
	}
	r = good
	r.BodySHA256 = shaOf([]byte("something else"))
	if err := f.s.RecordMapping(f.ctx, pa, r, body, j.fence); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("body hash mismatch: %v", err)
	}
	r = good
	r.Outcome = "applied"
	if err := f.s.RecordMapping(f.ctx, pa, r, body, j.fence); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("outcome %q must not be storable: %v", r.Outcome, err)
	}
	// accepted but never selected: nothing to map
	ub := unsel.body("mapped", 1, 1, 0)
	ur := unsel.mapping("mapped", 1, 1, 0, ub)
	if err := f.s.RecordMapping(f.ctx, pa, ur, ub, j.fence); err == nil {
		t.Fatal("mapping recorded for an unselected output")
	}
	if err := f.s.RecordMapping(f.ctx, pb, good, body, j.fence); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	if _, _, err := f.s.LoadMapping(f.ctx, pa, w.we, w.sha, j.cfg.MapperID()); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("a refused record left a mapping: %v", err)
	}
	if n := f.tryCount("SELECT count(*) FROM extraction_mappings"); n != 0 {
		t.Fatalf("%d mapping rows after refusals", n)
	}
	f.wantClass(w.we, model.OutcomeSelected)
	if err := f.s.RecordMapping(f.ctx, pa, good, body, j.fence); err != nil {
		t.Fatalf("the valid record after the refusals: %v", err)
	}
}

func TestP22b_E10_OutcomeClassesAreDistinguishable(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	cases := []struct {
		name              string
		outcome           string
		total, acc, rej   int
		class             model.OutcomeClass
		state             model.WorkState
		reason            model.ReasonCode
		wantReasonChecked bool
	}{
		{"empty", "empty", 0, 0, 0, model.OutcomeEmpty, model.WorkMapped, model.ReasonWindowEmptyOK, true},
		{"all_rejected", "all_rejected", 3, 0, 3, model.OutcomeAllRejected, model.WorkRejectedAll, "", false},
		{"partial", "mapped", 3, 2, 1, model.OutcomePartial, model.WorkMapped, "", false},
		{"mapped", "mapped", 3, 3, 0, model.OutcomeMapped, model.WorkMapped, "", false},
	}
	classes := map[model.OutcomeClass]bool{}
	var wins []*pwin
	for i, c := range cases {
		w := j.selected(i)
		wins = append(wins, w)
		rec, body := w.mustMap(c.outcome, c.total, c.acc, c.rej)
		o := f.wantClass(w.we, c.class)
		classes[o.Class] = true
		if o.Mapping == nil || jsonOf(*o.Mapping) != jsonOf(rec) || o.OutputSHA256 != w.sha || o.MapperID != j.cfg.MapperID() || o.ConfigID != j.rec.ConfigID || !o.BodyAvailable || o.Currency != "" {
			t.Fatalf("%s: outcome %+v", c.name, o)
		}
		if _, gb, err := f.s.LoadMapping(f.ctx, pa, w.we, w.sha, j.cfg.MapperID()); err != nil || !bytes.Equal(gb, body) {
			t.Fatalf("%s: LoadMapping %v", c.name, err)
		}
		st, why := f.workState(w.we)
		if st != c.state || (c.wantReasonChecked && why != c.reason) {
			t.Fatalf("%s: work state %s/%s, want %s/%s", c.name, st, why, c.state, c.reason)
		}
	}
	if len(classes) != 4 {
		t.Fatalf("classes are not distinguishable: %v", classes)
	}
	// selected, not mapped yet; and a work with nothing durable
	s := j.selected(4)
	f.wantClass(s.we, model.OutcomeSelected)
	bare := f.newWork(pa, j.rec, "sc", j.cr.Windows[5])
	if o, err := f.s.LoadOutcome(f.ctx, pa, bare); err != nil || o.Class != model.OutcomeNone {
		t.Fatalf("untouched work: %+v %v", o, err)
	}
	if _, err := f.s.LoadOutcome(f.ctx, pa, model.WorkEpoch{WorkKey: hexSHA("no-such-work"), Epoch: 1}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown work: %v", err)
	}
	if _, err := f.s.LoadOutcome(f.ctx, pb, wins[0].we); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	// none of them means applied: no marker, no installation, no canonical write
	p, err := f.s.Progress(f.ctx, pa, "a", "sc")
	if (err != nil && !errors.Is(err, model.ErrNotFound)) || p.AppliedManifest != "" {
		t.Fatalf("AppliedManifest moved: %+v %v", p, err)
	}
	for _, q := range []string{
		"SELECT count(*) FROM extraction_work WHERE state IN ('applied','empty_applied')",
		"SELECT count(*) FROM beliefs", "SELECT count(*) FROM belief_revisions", "SELECT count(*) FROM corrections", "SELECT count(*) FROM request_receipts",
		"SELECT (SELECT count(*) FROM extraction_window_install)+(SELECT count(*) FROM extraction_lineage)+(SELECT count(*) FROM extraction_owned)+(SELECT count(*) FROM extraction_applies)", // tables exist since 009; nothing is installed
	} {
		if n := f.count(q); n != 0 {
			t.Fatalf("%s = %d", q, n)
		}
	}
}

// ------------------------------------------------------------------ E09 outcomes after accept

func TestP22b_E09_NonOutputOutcomeClasses(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	inflight := j.admitted(0)
	f.wantClass(inflight.we, model.OutcomeInFlight)
	for i, c := range []struct {
		status string
		class  model.OutcomeClass
	}{{"failed", model.OutcomeFailed}, {"unknown", model.OutcomeUnknown}, {"cancelled", model.OutcomeCancelled}} {
		w := j.admitted(i + 1)
		if err := f.s.FinishAttempt(f.ctx, pa, model.AttemptResult{AttemptID: w.attempt, Status: c.status}, w.claim.Token); err != nil {
			t.Fatal(err)
		}
		f.wantClass(w.we, c.class)
	}
	// a late payload never turns these into an output class
	if o := f.outcome(inflight.we); o.Class != model.OutcomeInFlight || o.Mapping != nil {
		t.Fatalf("%+v", o)
	}
}

func TestP22b_E09_RejectAcceptedKeepsSpendAndIsIdempotent(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.accepted(0)
	sel := j.selected(1)
	before := totals(t, &jfx{fx: f.fx, t: t}, f.s, pa, j.rec.LedgerID)
	if before.SubscriptionCalls != 2 {
		t.Fatalf("fixture: %+v", before)
	}
	rec := w.invalid(model.ReasonItemDuplicateID)
	if err := f.s.RejectAccepted(f.ctx, pa, rec, j.fence); err != nil {
		t.Fatalf("RejectAccepted: %v", err)
	}
	o := f.wantClass(w.we, model.OutcomeSchemaInvalid)
	if o.Reason != model.ReasonSchemaInvalid || o.Cause != model.ReasonItemDuplicateID || o.AttemptID != w.attempt || o.OutputSHA256 != w.sha || o.Mapping != nil {
		t.Fatalf("outcome %+v", o)
	}
	d, err := f.s.LoadWork(f.ctx, pa, w.we.WorkKey)
	if err != nil || d.Epochs[0].SelectedAttemptID != "" || d.Epochs[0].SelectedOutputSHA != "" {
		t.Fatalf("selected must stay empty: %+v %v", d.Epochs, err)
	}
	if a := d.Epochs[0].Attempts[0]; a.Accepted || a.Status != "ok" {
		t.Fatalf("attempt must be rejected but keep its status: %+v", a)
	}
	if d.Work.State != model.WorkFailed || d.Work.Reason != model.ReasonSchemaInvalid {
		t.Fatalf("work %s/%s", d.Work.State, d.Work.Reason)
	}
	if _, err := f.s.LoadSelectedOutput(f.ctx, pa, w.we); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("rejected output is selectable: %v", err)
	}
	if _, err := f.s.SelectOutput(f.ctx, pa, w.we, w.attempt, w.sha, w.claim.Token); err == nil {
		t.Fatal("a rejected output was selected afterwards")
	}
	if after := totals(t, &jfx{fx: f.fx, t: t}, f.s, pa, j.rec.LedgerID); after != before {
		t.Fatalf("spend changed %+v -> %+v", before, after)
	}
	// replay (lost reply): same result, nothing doubled
	if err := f.s.RejectAccepted(f.ctx, pa, rec, j.fence); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n := f.tryCount("SELECT count(*) FROM extraction_window_outcomes WHERE work_key=?", w.we.WorkKey); n != 1 {
		t.Fatalf("%d outcome rows after replay", n)
	}
	if after := totals(t, &jfx{fx: f.fx, t: t}, f.s, pa, j.rec.LedgerID); after != before {
		t.Fatalf("replay changed spend: %+v", after)
	}
	// auth, a selected epoch and a wrong attempt are refused
	if err := f.s.RejectAccepted(f.ctx, pb, rec, j.fence); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	if err := f.s.RejectAccepted(f.ctx, pa, sel.invalid(model.ReasonItemDuplicateID), j.fence); err == nil {
		t.Fatal("a selected epoch was rejected")
	}
	f.wantClass(sel.we, model.OutcomeSelected)
}

func TestP22b_E09_DuplicateLocalIDPaidNeverSelected(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	bad := j.accepted(0)
	good := j.selected(1)
	if err := f.s.RejectAccepted(f.ctx, pa, bad.invalid(model.ReasonItemDuplicateID), j.fence); err != nil {
		t.Fatal(err)
	}
	lt := totals(t, &jfx{fx: f.fx, t: t}, f.s, pa, j.rec.LedgerID)
	if lt.SubscriptionCalls != 2 {
		t.Fatalf("the rejected window is paid: %+v", lt)
	}
	good.mustMap("mapped", 1, 1, 0) // the independent neighbor completes
	f.reopen()                      // durable across reopen
	o := f.wantClass(bad.we, model.OutcomeSchemaInvalid)
	if o.Cause != model.ReasonItemDuplicateID || o.Class == model.OutcomeEmpty {
		t.Fatalf("%+v", o)
	}
	if _, err := f.s.LoadSelectedOutput(f.ctx, pa, bad.we); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("duplicate local_id output selected: %v", err)
	}
	f.wantClass(good.we, model.OutcomeMapped)
	if err := f.s.RejectAccepted(f.ctx, pa, bad.invalid(model.ReasonItemDuplicateID), j.fence); err != nil {
		t.Fatalf("replay after reopen: %v", err)
	}
	if after := totals(t, &jfx{fx: f.fx, t: t}, f.s, pa, j.rec.LedgerID); after != lt {
		t.Fatalf("replay changed spend %+v -> %+v", lt, after)
	}
}

// ------------------------------------------------------------------ E11 resume list, currency

func TestP22b_E11_ListUnmapped(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	acc := j.accepted(0)
	sel := j.selected(1)
	done := j.selected(2)
	done.mustMap("mapped", 1, 1, 0)
	rej := j.accepted(3)
	if err := f.s.RejectAccepted(f.ctx, pa, rej.invalid(model.ReasonItemDuplicateID), j.fence); err != nil {
		t.Fatal(err)
	}
	flight := j.admitted(4)
	failed := j.admitted(5)
	if err := f.s.FinishAttempt(f.ctx, pa, model.AttemptResult{AttemptID: failed.attempt, Status: "failed"}, failed.claim.Token); err != nil {
		t.Fatal(err)
	}
	_ = flight
	got, err := f.s.ListUnmapped(f.ctx, pa, j.rec.ID)
	if err != nil {
		t.Fatalf("ListUnmapped: %v", err)
	}
	want := map[model.WorkEpoch]bool{acc.we: true, sel.we: true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want accepted+selected only", got)
	}
	for _, we := range got {
		if !want[we] {
			t.Fatalf("unexpected %v in %v", we, got)
		}
	}
	if _, err := f.s.ListUnmapped(f.ctx, pb, j.rec.ID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	if _, err := f.s.ListUnmapped(f.ctx, pa, "xjob-missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing job: %v", err)
	}
	// resume completes them
	sel.mustMap("mapped", 1, 1, 0)
	if err := f.s.RejectAccepted(f.ctx, pa, acc.invalid(model.ReasonItemDuplicateID), j.fence); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.ListUnmapped(f.ctx, pa, j.rec.ID); err != nil || len(got) != 0 {
		t.Fatalf("after resume: %v %v", got, err)
	}
}

func TestP22b_E11_CurrencyIsNotInTheRecordDigest(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.selected(0) // window 0 contains a/n1
	body := w.body("mapped", 2, 2, 0)
	rec := w.mapping("mapped", 2, 2, 0, body)
	f.s.faultAfterCommit = func(op string) error {
		if strings.Contains(op, "mapping") {
			return errBoom // commit succeeded, the reply is lost
		}
		return nil
	}
	if err := f.s.RecordMapping(f.ctx, pa, rec, body, j.fence); !errors.Is(err, errBoom) {
		t.Fatalf("lost reply not reported: %v", err)
	}
	f.s.faultAfterCommit = nil
	f.addCorrection("c-late", "a/n1") // the correction arrives before the replay
	if err := f.s.RecordMapping(f.ctx, pa, rec, body, j.fence); err != nil {
		t.Fatalf("replay after a correction must not conflict: %v", err)
	}
	o := f.outcome(w.we)
	if o.Currency != model.ReasonGuardCorrectionNew || o.Class != model.OutcomeStale || o.Mapping == nil || jsonOf(*o.Mapping) != jsonOf(rec) {
		t.Fatalf("currency is computed on read and the mapping stays as written: %+v", o)
	}
	got, _, err := f.s.LoadMapping(f.ctx, pa, w.we, w.sha, j.cfg.MapperID())
	if err != nil || jsonOf(got) != jsonOf(rec) {
		t.Fatalf("the stored record was altered by the currency: %s %v", jsonOf(got), err)
	}
	if n := f.tryCount("SELECT count(*) FROM extraction_mappings WHERE work_key=?", w.we.WorkKey); n != 1 {
		t.Fatalf("%d mapping rows", n)
	}
	if st, _ := f.workState(w.we); st != model.WorkMapped {
		t.Fatalf("currency must not rewrite the work state: %s", st)
	}
}

// ------------------------------------------------------------------ E15/E16 holes

func TestP22b_E15_UnavailableAndDeniedAreNeverEmpty(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.selected(0)
	rec, _ := w.mustMap("empty", 0, 0, 0)
	if o := f.wantClass(w.we, model.OutcomeEmpty); !o.BodyAvailable {
		t.Fatalf("fixture %+v", o)
	}
	// revoked access: denied, no body
	f.deny("a/n1")
	o, err := f.s.LoadOutcome(f.ctx, pa, w.we)
	switch {
	case err != nil && !errors.Is(err, model.ErrDenied):
		t.Fatalf("revoked: %v", err)
	case err == nil && (o.Class != model.OutcomeDenied || o.BodyAvailable || o.Class == model.OutcomeEmpty):
		t.Fatalf("revoked access reads as %+v", o)
	}
	if _, body, err := f.s.LoadMapping(f.ctx, pa, w.we, w.sha, j.cfg.MapperID()); len(body) != 0 || !errors.Is(err, model.ErrDenied) {
		t.Fatalf("revoked body released: %d bytes %v", len(body), err)
	}
	f.allow()
	if _, err := f.s.LoadOutcome(f.ctx, pb, w.we); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	// deleted source: the body is a hole, never an empty result
	f.materializeBlobs()
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "artS"); err != nil {
		t.Fatal(err)
	}
	o, err = f.s.LoadOutcome(f.ctx, pa, w.we)
	if err != nil && !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("deleted: %v", err)
	}
	if o.Class != model.OutcomeUnavailable || o.BodyAvailable || o.Class == model.OutcomeEmpty {
		t.Fatalf("deleted source reads as %+v", o)
	}
	got, body, err := f.s.LoadMapping(f.ctx, pa, w.we, w.sha, j.cfg.MapperID())
	if !errors.Is(err, model.ErrDeleted) || body != nil || got.BodySHA256 != rec.BodySHA256 || got.OutputSHA256 != w.sha {
		t.Fatalf("LoadMapping after deletion: metadata=%+v body=%v err=%v", got, body != nil, err)
	}
	if dbFilesContain(t, f.root, "P22B-MAPPING-BODY-MARKER") {
		t.Fatal("mapping body text survives the source deletion")
	}
}

// ------------------------------------------------------------------ B4 accounting

func metJ(t *testing.T, ledger string) (*jfx, model.JobRecord) {
	j := newJFX(t)
	rec := j.job(j.s, pa, ledger, metBudget(10_000_000, 3))
	return j, rec
}

func unknownSeq(j *jfx, ledger, attempt string) int64 {
	var seq int64
	if err := j.s.db.QueryRow("SELECT seq FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND kind='unknown'", ledger, attempt).Scan(&seq); err != nil {
		j.t.Fatalf("unknown row: %v", err)
	}
	return seq
}

func wantTotals(t *testing.T, got model.LedgerTotals, metered, open, unknownPico, unknownAttempts int64, what string) {
	t.Helper()
	if got.MeteredPicoUSD != metered || got.OpenReservedPico != open || got.UnknownReservedPico != unknownPico || got.UnknownAttempts != unknownAttempts {
		t.Fatalf("%s: totals %+v, want metered=%d open=%d unknown=%d unknown_attempts=%d", what, got, metered, open, unknownPico, unknownAttempts)
	}
}

const (
	reserveR = int64(1000)
	costC    = int64(300)
)

func TestP22b_B4_FreshUnknownWithCostBooksOnceAndHoldsReserve(t *testing.T) {
	j, rec := metJ(t, "p22b-b4-fresh")
	we := j.work(j.s, pa, rec, 1)
	c := j.mustClaim(j.s, pa, rec, we, "a-fresh", reserveR)
	res := costResult("a-fresh", "unknown", costC)
	in, out := int64(11), int64(7)
	res.Usage = runner.Usage{InputTokens: &in, OutputTokens: &out}
	if err := j.s.FinishAttempt(j.ctx, pa, res, c.Token); err != nil {
		t.Fatal(err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "unknown + known cost")
	// the same identity again: C is not added twice, the reserve is neither released nor doubled
	if err := j.s.FinishAttempt(j.ctx, pa, res, c.Token); err != nil {
		t.Fatal(err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "repeat of the same identity")
	if j.count("SELECT count(*) FROM extraction_ledger WHERE ledger_id=? AND attempt_id=?", rec.LedgerID, "a-fresh") > 2 {
		t.Fatal("the repeat appended ledger rows")
	}
	// the work stays unknown and is not selectable
	if st := j.str("SELECT state FROM extraction_work WHERE work_key=?", we.WorkKey); st != string(model.WorkUnknown) {
		t.Fatalf("work state %s", st)
	}
	// a different result for the same identity is a conflict, not a second booking
	if err := j.s.FinishAttempt(j.ctx, pa, costResult("a-fresh", "unknown", costC+1), c.Token); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("different cost: %v", err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "after the conflict")
}

func TestP22b_B4_LateUnknownWithCostBooksOnceAndHoldsReserve(t *testing.T) {
	j, rec := metJ(t, "p22b-b4-late")
	we := j.work(j.s, pa, rec, 1)
	c := j.mustClaim(j.s, pa, rec, we, "a-late", reserveR)
	j.expire(rec.ID)
	if n, err := j.s.RecoverExpired(j.ctx, pa); err != nil || n != 1 {
		t.Fatalf("RecoverExpired %d %v", n, err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), 0, 0, reserveR, 1, "recovered")
	res := costResult("a-late", "unknown", costC)
	if err := j.s.FinishAttempt(j.ctx, pa, res, c.Token); err != nil {
		t.Fatal(err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "late unknown + known cost")
	if err := j.s.FinishAttempt(j.ctx, pa, res, c.Token); err != nil {
		t.Fatal(err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "repeat of the late identity")
	if err := j.s.FinishAttempt(j.ctx, pa, costResult("a-late", "unknown", costC+5), c.Token); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("different late cost: %v", err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "after the late conflict")
}

func TestP22b_B4_ReconcileTotalsFNotCPlusF(t *testing.T) {
	const F = int64(500)
	run := func(t *testing.T, ledger, decision string, wantMetered, wantUnknown, wantUnknownAttempts int64, late bool) {
		j, rec := metJ(t, ledger)
		we := j.work(j.s, pa, rec, 1)
		c := j.mustClaim(j.s, pa, rec, we, "a-rec", reserveR)
		if late {
			j.expire(rec.ID)
			if _, err := j.s.RecoverExpired(j.ctx, pa); err != nil {
				t.Fatal(err)
			}
		}
		if err := j.s.FinishAttempt(j.ctx, pa, costResult("a-rec", "unknown", costC), c.Token); err != nil {
			t.Fatal(err)
		}
		wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "before reconcile")
		req := model.ReconcileRequest{OperationID: "op-1", LedgerID: rec.LedgerID, AttemptID: "a-rec", ExpectedKind: model.LedgerUnknown,
			ExpectedSeq: unknownSeq(j, rec.LedgerID, "a-rec"), Decision: decision, Reason: "operator", Evidence: "test"}
		switch decision {
		case model.ReconcileKnownCost:
			f := F
			req.MeteredPicoUSD = &f
		}
		if _, err := j.s.ReconcileLedger(j.ctx, owner, req); err != nil {
			t.Fatalf("ReconcileLedger: %v", err)
		}
		wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), wantMetered, 0, wantUnknown, wantUnknownAttempts, decision)
		if _, err := j.s.ReconcileLedger(j.ctx, owner, req); err != nil { // replay does not move totals
			t.Fatalf("replay: %v", err)
		}
		wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), wantMetered, 0, wantUnknown, wantUnknownAttempts, decision+" replay")
	}
	for _, late := range []bool{false, true} {
		name := map[bool]string{false: "fresh", true: "late"}[late]
		t.Run(name+"/known_cost", func(t *testing.T) { run(t, "p22b-rec-kc-"+name, model.ReconcileKnownCost, F, 0, 0, late) })
		t.Run(name+"/no_call", func(t *testing.T) { run(t, "p22b-rec-nc-"+name, model.ReconcileNoCall, 0, 0, 0, late) })
		t.Run(name+"/still_unknown", func(t *testing.T) {
			run(t, "p22b-rec-su-"+name, model.ReconcileStillUnknown, costC, reserveR, 1, late)
		})
	}
	// still_unknown keeps R and C; a later known_cost F still totals F
	j, rec := metJ(t, "p22b-rec-chain")
	we := j.work(j.s, pa, rec, 1)
	c := j.mustClaim(j.s, pa, rec, we, "a-chain", reserveR)
	if err := j.s.FinishAttempt(j.ctx, pa, costResult("a-chain", "unknown", costC), c.Token); err != nil {
		t.Fatal(err)
	}
	r1, err := j.s.ReconcileLedger(j.ctx, owner, model.ReconcileRequest{OperationID: "op-a", LedgerID: rec.LedgerID, AttemptID: "a-chain", ExpectedKind: model.LedgerUnknown,
		ExpectedSeq: unknownSeq(j, rec.LedgerID, "a-chain"), Decision: model.ReconcileStillUnknown, Reason: "checked"})
	if err != nil {
		t.Fatal(err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "still_unknown")
	f := F
	if _, err := j.s.ReconcileLedger(j.ctx, owner, model.ReconcileRequest{OperationID: "op-b", LedgerID: rec.LedgerID, AttemptID: "a-chain", ExpectedKind: model.LedgerReconcile,
		ExpectedSeq: r1.Seq, Decision: model.ReconcileKnownCost, MeteredPicoUSD: &f, Reason: "invoice"}); err != nil {
		t.Fatal(err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), F, 0, 0, 0, "known_cost after still_unknown")
}

func TestP22b_B4_LostReplyRepeatBooksNothingTwice(t *testing.T) {
	j, rec := metJ(t, "p22b-b4-lost")
	we := j.work(j.s, pa, rec, 1)
	c := j.mustClaim(j.s, pa, rec, we, "a-lost", reserveR)
	j.s.faultAfterCommit = func(op string) error {
		if strings.Contains(op, "accept") {
			return errBoom
		}
		return nil
	}
	res := costResult("a-lost", "unknown", costC)
	if err := j.s.FinishAttempt(j.ctx, pa, res, c.Token); !errors.Is(err, errBoom) {
		t.Fatalf("lost reply not reported: %v", err)
	}
	j.s.faultAfterCommit = nil
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "booked by the commit whose reply was lost")
	// the bounded cleanup repeats the identical call (same Cost, no repricing, no new dispatch)
	for i := 0; i < 3; i++ {
		if err := j.s.FinishAttempt(j.ctx, pa, res, c.Token); err != nil {
			t.Fatalf("repeat %d: %v", i, err)
		}
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "after repeats")
	if n := j.count("SELECT count(*) FROM extraction_attempts WHERE work_key=?", we.WorkKey); n != 1 {
		t.Fatalf("%d attempts: a repeat must not dispatch", n)
	}
	// same through the stale-token path: a late repeat after takeover books nothing more
	we2 := j.work(j.s, pa, rec, 2)
	c2 := j.mustClaim(j.s, pa, rec, we2, "a-lost2", reserveR)
	j.expire(rec.ID)
	if _, err := j.s.RecoverExpired(j.ctx, pa); err != nil {
		t.Fatal(err)
	}
	j.s.faultAfterCommit = func(op string) error {
		if strings.Contains(op, "accept") {
			return errBoom
		}
		return nil
	}
	res2 := costResult("a-lost2", "unknown", costC)
	if err := j.s.FinishAttempt(j.ctx, pa, res2, c2.Token); !errors.Is(err, errBoom) {
		t.Fatalf("late lost reply: %v", err)
	}
	j.s.faultAfterCommit = nil
	if err := j.s.FinishAttempt(j.ctx, pa, res2, c2.Token); err != nil {
		t.Fatal(err)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), 2*costC, 0, 2*reserveR, 2, "two lost replies, each booked once")
}

func TestP22b_B4_BookingUsesPinnedPriceTable(t *testing.T) {
	j, rec := metJ(t, "p22b-b4-price")
	pinned, err := j.s.LoadJob(j.ctx, pa, rec.ID)
	if err != nil || pinned.PriceTableID != "price-table-1" {
		t.Fatalf("LoadJob pin: %q %v", pinned.PriceTableID, err)
	}
	we := j.work(j.s, pa, rec, 1)
	c := j.mustClaim(j.s, pa, rec, we, "a-price", reserveR)
	if err := j.s.FinishAttempt(j.ctx, pa, costResult("a-price", "unknown", costC), c.Token); err != nil {
		t.Fatal(err)
	}
	// every row of the attempt, including the one that books C, carries the pinned table, never a current one
	if n := j.count("SELECT count(*) FROM extraction_ledger WHERE attempt_id=? AND price_table_id<>?", "a-price", pinned.PriceTableID); n != 0 {
		t.Fatalf("%d ledger rows under another price table", n)
	}
	if n := j.count("SELECT count(*) FROM extraction_ledger WHERE attempt_id=? AND d_metered_pico=?", "a-price", costC); n != 1 {
		t.Fatalf("%d rows book C", n)
	}
	wantTotals(t, totals(t, j, j.s, pa, rec.LedgerID), costC, 0, reserveR, 1, "pinned booking")
}
