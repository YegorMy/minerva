package morpheus

// RFC-014 P2.2b-b2 RED vectors, part 2 (see fresh_test.go for the header and part 1).
//
// vector                                                              -> test
//
//	E11 crash after capture: new executor, same capture/guard, one
//	    Generate in total                                               TestB2_E11_CrashAfterCapture
//	E11 crash after Accept: resume maps with a pure (nil-deps)
//	    executor, same attempt, 0 new Generate                          TestB2_E11_CrashAfterAccept
//	E11 crash after Select: resume maps, 0 new Generate                 TestB2_E11_CrashAfterSelect
//	E11 mapping committed, reply lost: resume is a replay              TestB2_E11_MappingCommitReplyLost
//	E11/R2 accepted-unselected duplicate local_id: ReadArtifact,
//	    RejectAccepted, selected empty, 0 Generate                      TestB2_E11_AcceptedDuplicateRejectedOnResume
//	E11 deleted/denied source body is a hole, never empty, no new call  TestB2_E11_HoleIsNeverEmptyNorARetry
//	E14 takeover of the SAME job during Run: old worker cannot
//	    publish, accounting once, no re-Generate                        TestB2_E14_TakeoverDuringRun
//	E14 takeover between Accept and Select: old worker stops, new
//	    owner finishes without Generate                                 TestB2_E14_TakeoverBeforePublication
//	E15 source denied after mapping: Resume reports the hole, 0
//	    calls, no recapture                                             TestB2_E15_ResumeReportsCurrencyWithoutRecapture
//	E13 lost Accept/Finish reply -> Pending finalize_unconfirmed;
//	    Finalize books once, no Generate                                TestB2_E13_LostReplyPendingAndFinalize
//	E13 Finalize price-table mismatch refuses, books nothing            TestB2_E13_FinalizePriceTableMismatch
//	E13 Finalize bounded 15s/<=5, WithoutCancel, identical call,
//	    no payload in errors, auth rechecked (fake store)               TestB2_E13_FinalizeBoundsAndIdentity
//	E16 executor store interface has no ReconcileLedger/apply/legacy    TestB2_E16_StoreInterfaceIsNarrow
//	E16 morpheus imports neither sqlite nor any apply path              TestB2_E16_ImportGraph
//	E07/B2 nil Generator/PriceSeam/Template: Resume works, RunWindow
//	    refuses with no store call                                      TestB2_NilLiveDependencies

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/runner"
	"aluna/minerva/storage"
)

// resumeAfterCrash expires the dead worker's lease and resumes with a pure executor (no live deps).
func (e *env) resumeAfterCrash(cs Store, we model.WorkEpoch) RunResult {
	e.t.Helper()
	e.expire(e.job.ID)
	r, err := e.exec(cs, "w2", false).Resume(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != DispDone {
		e.t.Fatalf("Resume after the crash: %+v %v", r, err)
	}
	return r
}

func TestB2_E11_CrashAfterCapture(t *testing.T) {
	e := newEnv(t, false)
	we := e.work(0)
	cs := newChaos(e.st)
	cs.crashAfter("CaptureWindow")
	_, err := e.exec(cs, "w1", true).RunWindow(e.ctx, e.job.ID, we)
	if !errors.Is(err, errCrash) || e.gen.count() != 0 {
		t.Fatalf("err %v calls %d", err, e.gen.count())
	}
	cap1, lerr := e.st.LoadCapture(e.ctx, pa, we)
	if lerr != nil {
		t.Fatal(lerr)
	}
	e.expire(e.job.ID)
	cs2 := newChaos(e.st)
	r, err := e.exec(cs2, "w2", true).RunWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != DispDone || e.gen.count() != 1 || cs2.n("CaptureWindow") != 0 {
		t.Fatalf("%+v %v calls %d captures %d (the stored capture must be reused)", r, err, e.gen.count(), cs2.n("CaptureWindow"))
	}
	cap2, _ := e.st.LoadCapture(e.ctx, pa, we)
	if cap2.Guard.SHA256() != cap1.Guard.SHA256() || string(e.gen.req(0).Input) != string(cap1.Input) {
		t.Fatal("identities moved across the crash")
	}
}

func TestB2_E11_CrashAfterAccept(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	cs := newChaos(e.st)
	cs.crashAfter("AcceptAttemptResult")
	// the reply is lost: RunWindow reports an unconfirmed acceptance, the commit did happen
	if r, _ := e.exec(cs, "w1", true).RunWindow(e.ctx, e.job.ID, we); r.Pending == nil {
		t.Fatalf("expected a pending finalize: %+v", r)
	}
	before := e.attempts(we)
	if len(before) != 1 || before[0].Status != "ok" || selectedOf(e, we) != "" {
		t.Fatalf("expected accepted-unselected: %+v", before)
	}
	r := e.resumeAfterCrash(e.st, we)
	after := e.attempts(we)
	if r.Outcome.Class != model.OutcomeMapped || e.gen.count() != 1 || len(after) != 1 || after[0].ID != before[0].ID || after[0].Fingerprint != before[0].Fingerprint {
		t.Fatalf("%+v calls %d attempts %+v", r.Outcome, e.gen.count(), after)
	}
	if e.totals(e.job).MeteredPicoUSD != 777 {
		t.Fatalf("spend: %+v", e.totals(e.job))
	}
	e.noApplyRows()
}

func TestB2_E11_CrashAfterSelect(t *testing.T) {
	e := newEnv(t, false)
	we := e.work(0)
	cs := newChaos(e.st)
	cs.crashAfter("SelectOutput")
	_, err := e.exec(cs, "w1", true).RunWindow(e.ctx, e.job.ID, we)
	if !errors.Is(err, errCrash) {
		t.Fatalf("err %v", err)
	}
	if selectedOf(e, we) == "" || e.count("SELECT count(*) FROM extraction_mappings") != 0 {
		t.Fatal("expected selected, not mapped")
	}
	cs2 := newChaos(e.st)
	e.expire(e.job.ID)
	r, err := e.exec(cs2, "w2", false).Resume(e.ctx, e.job.ID, we)
	if err != nil || r.Outcome.Class != model.OutcomeMapped || e.gen.count() != 1 || cs2.n("CaptureWindow") != 0 || cs2.n("AdmitAndClaimFenced") != 0 {
		t.Fatalf("%+v %v calls %d", r, err, e.gen.count())
	}
}

func TestB2_E11_MappingCommitReplyLost(t *testing.T) {
	e := newEnv(t, false)
	we := e.work(0)
	cs := newChaos(e.st)
	cs.loseReply("RecordMapping")
	_, err := e.exec(cs, "w1", true).RunWindow(e.ctx, e.job.ID, we)
	if !errors.Is(err, errLost) {
		t.Fatalf("err %v", err)
	}
	if e.count("SELECT count(*) FROM extraction_mappings") != 1 {
		t.Fatal("the mapping must be committed")
	}
	r := e.resumeAfterCrash(e.st, we)
	if r.Outcome.Class != model.OutcomeMapped || e.count("SELECT count(*) FROM extraction_mappings") != 1 || e.gen.count() != 1 {
		t.Fatalf("%+v calls %d", r.Outcome, e.gen.count())
	}
	// a pure executor holding no lease needs none for a mapped window
	if r2, err := e.exec(e.st, "w3", false).Resume(e.ctx, e.job.ID, we); err != nil || r2.Outcome.Class != model.OutcomeMapped {
		t.Fatalf("%+v %v", r2, err)
	}
}

func TestB2_E11_AcceptedDuplicateRejectedOnResume(t *testing.T) {
	e := newEnv(t, true)
	e.gen.always(runner.StatusOK, "good", "dup")
	we := e.work(0)
	cs := newChaos(e.st)
	cs.crashAfter("AcceptAttemptResult")
	_, _ = e.exec(cs, "w1", true).RunWindow(e.ctx, e.job.ID, we) // dies after the durable Accept
	if selectedOf(e, we) != "" {
		t.Fatal("nothing may be selected before validation")
	}
	r := e.resumeAfterCrash(e.st, we)
	if r.Outcome.Class != model.OutcomeSchemaInvalid || r.Outcome.Cause != model.ReasonItemDuplicateID || selectedOf(e, we) != "" || e.gen.count() != 1 {
		t.Fatalf("%+v calls %d", r.Outcome, e.gen.count())
	}
	if e.totals(e.job).MeteredPicoUSD != 777 || e.count("SELECT count(*) FROM extraction_window_outcomes") != 1 {
		t.Fatalf("spend or outcome row: %+v", e.totals(e.job))
	}
}

func TestB2_E11_HoleIsNeverEmptyNorARetry(t *testing.T) {
	for _, how := range []string{"denied", "deleted"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t, false)
			we := e.work(0)
			cs := newChaos(e.st)
			cs.crashAfter("AcceptAttemptResult")
			_, _ = e.exec(cs, "w1", true).RunWindow(e.ctx, e.job.ID, we)
			caps := e.count("SELECT count(*) FROM extraction_captures")
			if how == "denied" {
				e.deny("a/e1")
			} else if _, err := e.st.DeleteArtifact(e.ctx, owner, "art1"); err != nil {
				t.Fatal(err)
			}
			e.expire(e.job.ID)
			cs2 := newChaos(e.st)
			r, err := e.exec(cs2, "w2", false).Resume(e.ctx, e.job.ID, we)
			if err == nil || r.Disposition == DispDone || r.Outcome.Class == model.OutcomeEmpty {
				t.Fatalf("a hole must be visible: %+v %v", r, err)
			}
			if !errors.Is(err, model.ErrDeleted) && !errors.Is(err, model.ErrDenied) {
				t.Fatalf("hole error class: %v", err)
			}
			if e.gen.count() != 1 || cs2.n("CaptureWindow") != 0 || cs2.n("AdmitAndClaimFenced") != 0 || e.count("SELECT count(*) FROM extraction_captures") != caps || e.count("SELECT count(*) FROM extraction_mappings") != 0 {
				t.Fatal("a hole triggered a call, a recapture or a mapping")
			}
		})
	}
}

// ------------------------------------------------------------------ E14

func TestB2_E14_TakeoverDuringRun(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	entered, release := make(chan struct{}), make(chan struct{})
	e.gen.onRun = func(context.Context, runner.Request) { close(entered); <-release }
	type res struct {
		r   RunResult
		err error
	}
	done := make(chan res, 1)
	xa := e.exec(e.st, "A", true)
	go func() {
		r, err := xa.RunWindow(e.ctx, e.job.ID, we)
		done <- res{r, err}
	}()
	waitEntered(t, entered)
	e.expire(e.job.ID)
	if _, err := e.st.AcquireProcessingLease(e.ctx, pa, e.job.ID, "B", time.Hour); err != nil { // the SAME job, a new term
		t.Fatal(err)
	}
	close(release)
	a := <-done
	if a.r.Disposition != DispRefused || a.r.Reason != model.ReasonLeaseLost || a.err == nil {
		t.Fatalf("old worker: %+v %v", a.r, a.err)
	}
	if selectedOf(e, we) != "" || e.count("SELECT count(*) FROM extraction_mappings") != 0 || e.count("SELECT count(*) FROM extraction_window_outcomes") != 0 {
		t.Fatal("the old worker published")
	}
	if tot := e.totals(e.job); tot.MeteredPicoUSD != 777 || e.gen.count() != 1 {
		t.Fatalf("accounting must happen once: %+v calls %d", tot, e.gen.count())
	}
	e.expire(e.job.ID)
	r, err := e.exec(e.st, "C", true).Resume(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != DispNeedsRecover || r.Outcome.Class != model.OutcomeUnknown || e.gen.count() != 1 || len(e.detail(we).Epochs) != 1 {
		t.Fatalf("an unknown outcome is never re-dispatched: %+v %v calls %d", r, err, e.gen.count())
	}
	if e.totals(e.job).MeteredPicoUSD != 777 {
		t.Fatal("cost booked twice")
	}
}

func TestB2_E14_TakeoverBeforePublication(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	cs := newChaos(e.st)
	cs.after["AcceptAttemptResult"] = func(err error) error {
		if err == nil {
			e.expire(e.job.ID)
			if _, aerr := e.st.AcquireProcessingLease(e.ctx, pa, e.job.ID, "B", time.Hour); aerr != nil {
				t.Errorf("takeover: %v", aerr)
			}
		}
		return err
	}
	r, err := e.exec(cs, "A", true).RunWindow(e.ctx, e.job.ID, we)
	if r.Disposition != DispRefused || r.Reason != model.ReasonLeaseLost || err == nil {
		t.Fatalf("old worker: %+v %v", r, err)
	}
	if cs.n("SelectOutput") != 0 || cs.n("RecordMapping") != 0 || cs.n("RejectAccepted") != 0 || selectedOf(e, we) != "" {
		t.Fatal("the old worker published after losing the lease")
	}
	if e.totals(e.job).MeteredPicoUSD != 777 {
		t.Fatalf("spend must be booked once: %+v", e.totals(e.job))
	}
	e.expire(e.job.ID)
	rr, err := e.exec(e.st, "C", false).Resume(e.ctx, e.job.ID, we)
	if err != nil || rr.Outcome.Class != model.OutcomeMapped || e.gen.count() != 1 || e.totals(e.job).MeteredPicoUSD != 777 {
		t.Fatalf("new owner: %+v %v calls %d", rr, err, e.gen.count())
	}
}

// ------------------------------------------------------------------ E15

func TestB2_E15_ResumeReportsCurrencyWithoutRecapture(t *testing.T) {
	e := newEnv(t, false)
	we := e.work(0)
	e.mustRun(e.exec(e.st, "w1", true), we)
	mapped := e.outcome(we).Mapping
	caps := e.count("SELECT count(*) FROM extraction_captures")
	e.deny("a/e1")
	cs := newChaos(e.st)
	r, err := e.exec(cs, "w2", false).Resume(e.ctx, e.job.ID, we)
	if err != nil {
		t.Fatalf("a recorded mapping is reported, not an error: %v", err)
	}
	if r.Outcome.Class != model.OutcomeDenied && r.Outcome.Class != model.OutcomeStale && r.Outcome.Class != model.OutcomeUnavailable {
		t.Fatalf("revoked access must show as a hole: %+v", r.Outcome)
	}
	if r.Outcome.Class == model.OutcomeEmpty || cs.n("CaptureWindow") != 0 || e.gen.count() != 1 || e.count("SELECT count(*) FROM extraction_captures") != caps {
		t.Fatal("recapture or call")
	}
	e.deny()
	back := e.outcome(we)
	if back.Mapping == nil || back.Mapping.BodySHA256 != mapped.BodySHA256 {
		t.Fatal("the immutable mapping changed")
	}
}

// ------------------------------------------------------------------ E13

func TestB2_E13_LostReplyPendingAndFinalize(t *testing.T) {
	for _, st := range []runner.Status{runner.StatusOK, runner.StatusFailed} {
		t.Run(string(st), func(t *testing.T) {
			e := newEnv(t, true)
			e.gen.always(st, "good")
			we := e.work(0)
			cs := newChaos(e.st)
			name := "AcceptAttemptResult"
			if st != runner.StatusOK {
				name = "FinishAttempt"
			}
			cs.loseReply(name)
			x := e.exec(cs, "w1", true)
			r, err := x.RunWindow(e.ctx, e.job.ID, we)
			if err != nil || r.Pending == nil || r.Reason != model.ReasonFinalizeUnconfirmed || r.Disposition != DispNeedsRecover {
				t.Fatalf("%+v %v", r, err)
			}
			p := r.Pending
			if p.AttemptID == "" || p.PriceTableID != "pt-1" || p.Processing.JobID != e.job.ID || p.Result.Cost == nil || *p.Result.Cost != 777 || (st == runner.StatusOK) != (len(p.Payload) > 0) {
				t.Fatalf("pending identity: %+v", p)
			}
			cs.after = map[string]func(error) error{}
			ctx, cancel := context.WithCancel(e.ctx)
			cancel() // Finalize runs on WithoutCancel
			fr, err := x.Finalize(ctx, *p)
			// accounting is not completion: an accepted-but-unmapped window still needs Resume
			wantDisp := DispDone
			if st == runner.StatusOK {
				wantDisp = DispNeedsRecover
			}
			if err != nil || fr.Pending != nil || fr.Disposition != wantDisp || fr.Outcome.WorkEpoch != we || (st == runner.StatusOK) == (fr.Outcome.Class == model.OutcomeFailed) {
				t.Fatalf("Finalize: %+v %v", fr, err)
			}
			again, err := x.Finalize(e.ctx, *p) // idempotent
			if err != nil || again.Pending != nil {
				t.Fatalf("second Finalize: %+v %v", again, err)
			}
			if e.gen.count() != 1 || e.totals(e.job).MeteredPicoUSD != 777 || len(e.attempts(we)) != 1 {
				t.Fatalf("booking: %+v calls %d", e.totals(e.job), e.gen.count())
			}
			// the rest of the window is completed by Resume without the model
			if st == runner.StatusOK {
				rr, err := x.Resume(e.ctx, e.job.ID, we)
				if err != nil || rr.Outcome.Class != model.OutcomeMapped || e.gen.count() != 1 {
					t.Fatalf("%+v %v", rr, err)
				}
			}
		})
	}
}

func TestB2_E13_FinalizePriceTableMismatch(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	cs := newChaos(e.st)
	cs.before["AcceptAttemptResult"] = func() error { return errCrash } // the accept never reached storage
	x := e.exec(cs, "w1", true)
	r, err := x.RunWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Pending == nil {
		t.Fatalf("%+v %v", r, err)
	}
	cs.before = map[string]func() error{}
	bad := *r.Pending
	bad.PriceTableID = "pt-changed"
	n := cs.n("AcceptAttemptResult")
	fr, err := x.Finalize(e.ctx, bad)
	if err == nil || fr.Disposition != DispRefused || cs.n("AcceptAttemptResult") != n {
		t.Fatalf("mismatch must refuse without a store call: %+v %v", fr, err)
	}
	if tot := e.totals(e.job); tot.MeteredPicoUSD != 0 || e.gen.count() != 1 {
		t.Fatalf("a refused Finalize booked: %+v", tot)
	}
	// the true pending still finalizes with live deps absent
	pure := e.exec(e.st, "w1", false)
	if fr, err := pure.Finalize(e.ctx, *r.Pending); err != nil || fr.Pending != nil {
		t.Fatalf("%+v %v", fr, err)
	}
	if e.totals(e.job).MeteredPicoUSD != 777 {
		t.Fatalf("%+v", e.totals(e.job))
	}
}

// fakeStore scripts Accept/Finish/LoadJob for Finalize; every other Store method panics (nil).
type fakeStore struct {
	Store
	priceTable string
	loadErr    error
	acceptErrs []error // consumed in order; then success
	block      bool
	accepts    []fakeCall
	finishes   []fakeCall
}
type fakeCall struct {
	res     model.AttemptResult
	payload []byte
	fence   model.ClaimToken
	ctxErr  error
}

// LoadWork serves the attempt pendingFor names: att-1 of epoch 1, admitted by job-1.
func (f *fakeStore) LoadWork(ctx context.Context, a model.Auth, key string) (storage.WorkDetail, error) {
	if f.loadErr != nil {
		return storage.WorkDetail{}, f.loadErr
	}
	we := pendingWorkEpoch
	return storage.WorkDetail{Epochs: []storage.EpochDetail{{Epoch: we.Epoch, Attempts: []model.AttemptRecord{{ID: "att-1", JobID: "job-1", WorkEpoch: we, Status: "intent"}}}}}, nil
}

var pendingWorkEpoch = model.WorkEpoch{WorkKey: strings.Repeat("c", 64), Epoch: 1}

func (f *fakeStore) LoadJob(ctx context.Context, a model.Auth, id string) (model.JobRecord, error) {
	if f.loadErr != nil {
		return model.JobRecord{}, f.loadErr
	}
	return model.JobRecord{ID: id, JobSpec: model.JobSpec{PriceTableID: f.priceTable, LedgerID: "l"}}, nil
}
func (f *fakeStore) next(ctx context.Context) error {
	if f.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if len(f.acceptErrs) > 0 {
		e := f.acceptErrs[0]
		f.acceptErrs = f.acceptErrs[1:]
		return e
	}
	return nil
}
func (f *fakeStore) AcceptAttemptResult(ctx context.Context, a model.Auth, res model.AttemptResult, p []byte, t model.ClaimToken) (storage.AcceptOutcome, error) {
	f.accepts = append(f.accepts, fakeCall{res, p, t, ctx.Err()})
	if err := f.next(ctx); err != nil {
		return storage.AcceptOutcome{}, err
	}
	return storage.AcceptOutcome{Accepted: true}, nil
}
func (f *fakeStore) FinishAttempt(ctx context.Context, a model.Auth, res model.AttemptResult, t model.ClaimToken) error {
	f.finishes = append(f.finishes, fakeCall{res, nil, t, ctx.Err()})
	return f.next(ctx)
}
func (f *fakeStore) LoadOutcome(ctx context.Context, a model.Auth, we model.WorkEpoch) (model.WindowOutcome, error) {
	return model.WindowOutcome{WorkEpoch: we, Class: model.OutcomeFailed}, nil
}

func pendingFor(status string) model.PendingFinalize {
	cost := int64(777)
	res := model.AttemptResult{AttemptID: "att-1", Status: status, Cost: &cost}
	var payload []byte
	if status == "ok" {
		payload = []byte(secret)
		res.OutputSHA = shaOf(payload)
	}
	return model.PendingFinalize{WorkEpoch: pendingWorkEpoch, AttemptID: "att-1", Fence: 3, Processing: model.ProcessingFence{JobID: "job-1", Owner: "w1", LeaseTerm: 2}, Result: res, Payload: payload, PriceTableID: "pt-1"}
}

func TestB2_E13_FinalizeBoundsAndIdentity(t *testing.T) {
	mk := func(f *fakeStore, mod ...func(*Config)) *Executor {
		c := Config{Owner: "w1", Cleanup: CleanupConfig{Bound: 15 * time.Second, MaxAttempts: 5, Backoff: time.Millisecond}}
		for _, m := range mod {
			m(&c)
		}
		x, err := New(pa, f, nil, nil, nil, c)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	t.Run("identical call repeated on a live context", func(t *testing.T) {
		f := &fakeStore{priceTable: "pt-1", acceptErrs: []error{errors.New("lost"), errors.New("lost")}}
		p := pendingFor("ok")
		r, err := mk(f).Finalize(cancelled, p)
		if err != nil || r.Pending != nil || r.Disposition != DispDone || len(f.accepts) != 3 {
			t.Fatalf("%+v %v calls %d", r, err, len(f.accepts))
		}
		for _, c := range f.accepts {
			if c.ctxErr != nil || !reflect.DeepEqual(c.res, p.Result) || string(c.payload) != secret || c.fence != p.Fence {
				t.Fatalf("repeat is not identical or ran on a cancelled ctx: %+v", c)
			}
		}
	})
	t.Run("failed status repeats FinishAttempt", func(t *testing.T) {
		f := &fakeStore{priceTable: "pt-1", acceptErrs: []error{errors.New("lost")}}
		r, err := mk(f).Finalize(cancelled, pendingFor("failed"))
		if err != nil || r.Pending != nil || len(f.finishes) != 2 || len(f.accepts) != 0 {
			t.Fatalf("%+v %v finishes %d accepts %d", r, err, len(f.finishes), len(f.accepts))
		}
	})
	t.Run("at most five attempts, then still pending without a payload leak", func(t *testing.T) {
		boom := errors.New("store down")
		f := &fakeStore{priceTable: "pt-1", acceptErrs: []error{boom, boom, boom, boom, boom, boom, boom}}
		r, err := mk(f).Finalize(context.Background(), pendingFor("ok"))
		if len(f.accepts) != 5 || r.Pending == nil || r.Reason != model.ReasonFinalizeUnconfirmed || r.Disposition != DispNeedsRecover {
			t.Fatalf("%+v %v calls %d", r, err, len(f.accepts))
		}
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Fatal("payload leaked into an error")
		}
	})
	t.Run("bounded in time", func(t *testing.T) {
		f := &fakeStore{priceTable: "pt-1", block: true}
		x := mk(f, func(c *Config) { c.Cleanup.Bound = 150 * time.Millisecond })
		start := time.Now()
		r, _ := x.Finalize(context.Background(), pendingFor("ok"))
		if time.Since(start) > 3*time.Second || r.Pending == nil || len(f.accepts) < 1 || len(f.accepts) > 5 {
			t.Fatalf("elapsed %v pending %v calls %d", time.Since(start), r.Pending != nil, len(f.accepts))
		}
	})
	t.Run("price table mismatch refuses before any booking", func(t *testing.T) {
		f := &fakeStore{priceTable: "pt-2"}
		r, err := mk(f).Finalize(context.Background(), pendingFor("ok"))
		if err == nil || r.Disposition != DispRefused || len(f.accepts) != 0 || len(f.finishes) != 0 {
			t.Fatalf("%+v %v", r, err)
		}
	})
	t.Run("auth is rechecked through the store", func(t *testing.T) {
		f := &fakeStore{priceTable: "pt-1", loadErr: model.ErrDenied}
		_, err := mk(f).Finalize(context.Background(), pendingFor("ok"))
		if !errors.Is(err, model.ErrDenied) || len(f.accepts) != 0 {
			t.Fatalf("%v calls %d", err, len(f.accepts))
		}
	})
}

// ------------------------------------------------------------------ E16 / nil deps

type panicStore struct{ Store }

func TestB2_NilLiveDependencies(t *testing.T) {
	x, err := New(pa, panicStore{}, nil, nil, nil, Config{Owner: "w"})
	if err != nil {
		t.Fatalf("New must accept nil Generator, PriceSeam and Template: %v", err)
	}
	r, err := x.RunWindow(context.Background(), "job", model.WorkEpoch{WorkKey: strings.Repeat("a", 64), Epoch: 1})
	wantReason(t, err, model.ErrInvalid, model.ReasonUnsupportedMode)
	if r.Disposition != DispRefused { // panicStore would have panicked on any store call
		t.Fatalf("%+v", r)
	}
	// Explicit retry is refused the same way, also with every live dependency present
	e := newEnv(t, false)
	tm := e.tmpl
	x2, _ := New(pa, panicStore{}, e.gen, e.ps, nil, Config{Owner: "w", Explicit: RetryExplicit, Template: &tm})
	if _, err := x2.RunWindow(context.Background(), "job", model.WorkEpoch{WorkKey: strings.Repeat("a", 64), Epoch: 1}); !errors.Is(err, model.ErrInvalid) || model.ReasonOf(err) != model.ReasonUnsupportedMode {
		t.Fatalf("explicit retry: %v", err)
	}
	if e.gen.count() != 0 {
		t.Fatal("called")
	}
}

func TestB2_E16_StoreInterfaceIsNarrow(t *testing.T) {
	st := reflect.TypeOf((*Store)(nil)).Elem()
	have := map[string]bool{}
	for i := 0; i < st.NumMethod(); i++ {
		have[st.Method(i).Name] = true
	}
	for _, bad := range []string{"ReconcileLedger", "AdmitAndClaim", "ReclaimAccepted", "AcquireLease", "ReleaseAccepted", "NewEpoch", "FinalizeStale", "ProcessingFenceOf", "CreateJob", "EnsureWork", "RecoverExpired"} {
		if have[bad] {
			t.Errorf("morpheus.Store must not have %s", bad)
		}
	}
	for name := range have {
		l := strings.ToLower(name)
		if strings.Contains(l, "apply") || strings.Contains(l, "install") || strings.Contains(l, "lineage") {
			t.Errorf("morpheus.Store has an apply-path method %s", name)
		}
	}
	for _, must := range []string{"AcquireProcessingLease", "RenewLease", "AdmitAndClaimFenced", "ReclaimAcceptedFenced", "ReadArtifact", "RejectAccepted", "RecordMapping", "LoadOutcome", "LoadJob"} {
		if !have[must] {
			t.Errorf("morpheus.Store lacks %s", must)
		}
	}
}

func TestB2_E16_ImportGraph(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		n++
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			l := strings.ToLower(p)
			if strings.Contains(p, "internal/storage") || strings.Contains(p, "experiments") || strings.Contains(l, "sqlite") || strings.Contains(l, "apply") || strings.Contains(l, "install") || strings.Contains(l, "/cli") {
				t.Errorf("%s imports %s", f, p)
			}
		}
	}
	if n == 0 {
		if _, err := os.Stat("morpheus.go"); err != nil {
			t.Fatal("no production files found")
		}
	}
}
