package morpheus

import (
	"context"
	"errors"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"reflect"
	"testing"
	"time"

	"github.com/YegorMy/minerva/storage"
)

func TestSolReviewMappingBodyEnforced(t *testing.T) {
	for _, mode := range []string{"garbage", "contradictory-metadata"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t, false)
			we := e.work(0)
			cs := newChaos(e.st)
			cs.before["RecordMapping"] = func() error { return errCrash }
			x := e.exec(cs, "A", true)
			_, _ = x.RunWindow(e.ctx, e.job.ID, we)
			so, err := e.st.LoadSelectedOutput(e.ctx, pa, we)
			if err != nil {
				t.Fatal(err)
			}
			raw := []byte("not a mapping body")
			if mode == "contradictory-metadata" {
				raw, err = model.EncodeMappingBody(model.MappingBody{Version: model.MappingBodyVersion, Outcome: model.MappingEmpty})
				if err != nil {
					t.Fatal(err)
				}
			}
			rec := model.MappingRecord{WorkEpoch: we, OutputSHA256: so.OutputSHA256, MapperID: e.cfg.MapperID(), ConfigID: e.cfg.ID(), BodySHA256: shaOf(raw), Outcome: "mapped", ItemsTotal: 1, ItemsAccepted: 1}
			if err := rec.CheckBody(raw); err == nil {
				t.Fatal("probe must provide invalid body/metadata")
			}
			if err := e.st.RecordMapping(e.ctx, pa, rec, raw, x.fences[e.job.ID]); err == nil {
				t.Fatalf("RecordMapping accepted %s, outcome=%s, durable mappings=%d", mode, e.outcome(we).Class, e.count("SELECT count(*) FROM extraction_mappings"))
			}
		})
	}
}

func TestSolReviewUnsupportedSemanticVersions(t *testing.T) {
	for _, field := range []string{"mapping", "resolver", "time", "visible", "output_schema"} {
		t.Run(field, func(t *testing.T) {
			e := newEnv(t, false)
			switch field {
			case "mapping":
				e.cfg.MappingVersion = "mapping/unsupported"
			case "resolver":
				e.cfg.ResolverVersion = "resolver/unsupported"
			case "time":
				e.cfg.TimePolicy = "time/unsupported"
			case "visible":
				e.cfg.VisibleParts = "visible/unsupported"
			case "output_schema":
				e.cfg.OutputSchemaVer = "output/unsupported"
			}
			e.job = e.newJob("future-"+field, e.job.Budget)
			we := e.work(0)
			r, err := e.exec(e.st, "A", true).RunWindow(e.ctx, e.job.ID, we)
			if err == nil || e.gen.count() != 0 {
				t.Fatalf("unsupported %s: err=%v disposition=%s outcome=%s Generate=%d", field, err, r.Disposition, r.Outcome.Class, e.gen.count())
			}
		})
	}
}

type solBackend struct {
	p     runner.Profile
	calls int
}

func (b *solBackend) Profile() runner.Profile { return b.p }
func (b *solBackend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	b.calls++
	return runner.Completion{Status: runner.StatusOK, Content: outputFor(req, "good"), Usage: okUsage()}
}

func TestSolReviewConfirmedNoCallAccounting(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	cs := newChaos(e.st)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	cs.after["AdmitAndClaimFenced"] = func(err error) error {
		if err == nil {
			cancel()
		}
		return err
	}
	e.ps.costOK = false // missing usage is unknown to the ordinary price seam
	b := &solBackend{p: e.gen.profile}
	x, err := New(pa, cs, BackendGenerator(b), e.ps, nil, Config{Owner: "A", Template: &e.tmpl})
	if err != nil {
		t.Fatal(err)
	}
	r, err := x.RunWindow(ctx, e.job.ID, we)
	if err != nil {
		t.Fatal(err)
	}
	tot := e.totals(e.job)
	att := e.attempts(we)[0]
	if b.calls != 0 {
		t.Fatal("test dispatched")
	}
	if tot.UnknownAttempts != 0 || tot.UnknownReservedPico != 0 || tot.OpenReservedPico != 0 {
		t.Fatalf("confirmed no-call retains uncertainty: outcome=%s status=%s adapter_attempts=%d provider_requests=%v totals=%+v", r.Outcome.Class, att.Status, att.Usage.AdapterAttempts, att.Usage.ProviderRequests, tot)
	}
}

func TestSolReviewDefinitiveAcceptRefusal(t *testing.T) {
	for _, refusal := range []error{model.ErrDenied, model.ErrInvalid, model.Reasoned(model.ErrConflict, model.ReasonRequestConflict)} {
		t.Run(refusal.Error(), func(t *testing.T) {
			e := newEnv(t, true)
			we := e.work(0)
			cs := newChaos(e.st)
			cs.before["AcceptAttemptResult"] = func() error { return refusal }
			r, err := e.exec(cs, "A", true).RunWindow(e.ctx, e.job.ID, we)
			if !errors.Is(err, refusal) || r.Disposition != DispRefused {
				t.Fatalf("definite refusal hidden: disposition=%s reason=%s err=%v pending=%t", r.Disposition, r.Reason, err, r.Pending != nil)
			}
		})
	}
}

func TestSolReviewFinalizeIdentityAndOutcome(t *testing.T) {
	t.Run("different-job-price-pin", func(t *testing.T) {
		e := newEnv(t, true)
		first := e.job
		spec := e.job.JobSpec
		spec.LedgerID = "second-ledger"
		spec.PriceTableID = "pt-2"
		second, err := e.st.CreateJob(e.ctx, pa, spec)
		if err != nil {
			t.Fatal(err)
		}
		e.job = second
		e.ps.table = "pt-2"
		we := e.work(0)
		cs := newChaos(e.st)
		cs.before["AcceptAttemptResult"] = func() error { return errCrash }
		r, err := e.exec(cs, "B", true).RunWindow(e.ctx, second.ID, we)
		if err != nil || r.Pending == nil {
			t.Fatal("no pending", err)
		}
		bad := *r.Pending
		bad.Processing.JobID = first.ID
		bad.PriceTableID = first.PriceTableID
		fr, err := e.exec(e.st, "B", false).Finalize(e.ctx, bad)
		if err == nil || e.totals(second).MeteredPicoUSD != 0 {
			t.Fatalf("mixed pending/job accepted: disposition=%s err=%v charged=%d", fr.Disposition, err, e.totals(second).MeteredPicoUSD)
		}
	})
	t.Run("unknown-is-not-empty-done", func(t *testing.T) {
		e := newEnv(t, true)
		we := e.work(0)
		e.gen.always(runner.StatusUnknown)
		cs := newChaos(e.st)
		cs.loseReply("FinishAttempt")
		r, err := e.exec(cs, "A", true).RunWindow(e.ctx, e.job.ID, we)
		if err != nil || r.Pending == nil {
			t.Fatal("no pending", err)
		}
		fr, err := e.exec(e.st, "B", false).Finalize(e.ctx, *r.Pending)
		if err != nil {
			t.Fatal(err)
		}
		if fr.Outcome.WorkEpoch != we || fr.Outcome.Class != model.OutcomeUnknown || fr.Disposition != DispNeedsRecover {
			t.Fatalf("finalized unknown lost identity/status: %+v", fr)
		}
	})
	t.Run("conflict-not-unconfirmed", func(t *testing.T) {
		f := &fakeStore{priceTable: "pt-1", acceptErrs: []error{model.ErrConflict, model.ErrConflict, model.ErrConflict}}
		x, err := New(pa, f, nil, nil, nil, Config{Owner: "A", Cleanup: CleanupConfig{Bound: time.Second, MaxAttempts: 2, Backoff: time.Millisecond}})
		if err != nil {
			t.Fatal(err)
		}
		r, err := x.Finalize(context.Background(), pendingFor("ok"))
		if !errors.Is(err, model.ErrConflict) || r.Disposition != DispRefused {
			t.Fatalf("conflict hidden: disposition=%s reason=%s err=%v", r.Disposition, r.Reason, err)
		}
	})
}

type solDeltaCancelBackend struct {
	p        runner.Profile
	cancel   context.CancelFunc
	requests int64
	calls    int
}

func (b *solDeltaCancelBackend) Profile() runner.Profile { return b.p }
func (b *solDeltaCancelBackend) Generate(context.Context, runner.Request) runner.Completion {
	b.calls++
	b.cancel()
	return runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled,
		Usage: runner.Usage{ProviderRequests: ptr(b.requests)}}
}

func TestSolDeltaBackendProvenNoCall(t *testing.T) {
	for _, requests := range []int64{0, 1} {
		name := "zero-provider-requests"
		if requests == 1 {
			name = "dispatched-control"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true)
			we := e.work(0)
			e.ps.costOK = false
			ctx, cancel := context.WithCancel(e.ctx)
			defer cancel()
			b := &solDeltaCancelBackend{p: e.gen.profile, cancel: cancel, requests: requests}
			x, err := New(pa, e.st, BackendGenerator(b), e.ps, nil, Config{Owner: "A", Template: &e.tmpl})
			if err != nil {
				t.Fatal(err)
			}
			r, err := x.RunWindow(ctx, e.job.ID, we)
			if err != nil {
				t.Fatal(err)
			}
			a := e.attempts(we)[0]
			if b.calls != 1 || a.Usage.AdapterAttempts != 1 || a.Usage.ProviderRequests == nil || *a.Usage.ProviderRequests != requests {
				t.Fatal("probe did not exercise real Runner adapter-entry path")
			}
			tot := e.totals(e.job)
			if requests == 0 && (tot.UnknownAttempts != 0 || tot.UnknownReservedPico != 0 || tot.OpenReservedPico != 0) {
				t.Fatalf("Runner confirmed zero provider requests but outcome=%s status=%s, totals=%+v", r.Outcome.Class, a.Status, tot)
			}
			if requests == 1 && (tot.UnknownAttempts != 1 || tot.UnknownReservedPico != 1000) {
				t.Fatalf("dispatched control lost uncertainty: %+v", tot)
			}
		})
	}
}

type solDeltaReadFailStore struct {
	Store
	method string
	err    error
}

func (s solDeltaReadFailStore) LoadWork(ctx context.Context, a model.Auth, k string) (storage.WorkDetail, error) {
	if s.method == "LoadWork" {
		return storage.WorkDetail{}, s.err
	}
	return s.Store.LoadWork(ctx, a, k)
}
func (s solDeltaReadFailStore) LoadJob(ctx context.Context, a model.Auth, k string) (model.JobRecord, error) {
	if s.method == "LoadJob" {
		return model.JobRecord{}, s.err
	}
	return s.Store.LoadJob(ctx, a, k)
}
func (s solDeltaReadFailStore) LoadOutcome(ctx context.Context, a model.Auth, we model.WorkEpoch) (model.WindowOutcome, error) {
	if s.method == "LoadOutcome" {
		return model.WindowOutcome{}, s.err
	}
	return s.Store.LoadOutcome(ctx, a, we)
}

func TestSolDeltaFinalizeReadFailures(t *testing.T) {
	for _, method := range []string{"LoadWork", "LoadJob", "LoadOutcome"} {
		t.Run(method, func(t *testing.T) {
			e := newEnv(t, true)
			we := e.work(0)
			cs := newChaos(e.st)
			cs.before["AcceptAttemptResult"] = func() error { return errCrash }
			r, err := e.exec(cs, "A", true).RunWindow(e.ctx, e.job.ID, we)
			if err != nil || r.Pending == nil {
				t.Fatal("no pending", err)
			}
			fs := solDeltaReadFailStore{Store: e.st, method: method, err: errors.New("transient sqlite read failure")}
			fr, err := e.exec(fs, "B", false).Finalize(e.ctx, *r.Pending)
			if method == "LoadOutcome" {
				if fr.Pending != nil || fr.Reason == model.ReasonFinalizeUnconfirmed || fr.Outcome.WorkEpoch != we || e.totals(e.job).MeteredPicoUSD != 777 {
					t.Fatalf("confirmed write became ambiguous: %+v err=%v", fr, err)
				}
				return
			}
			if fr.Disposition != DispNeedsRecover || fr.Pending == nil || fr.Reason != model.ReasonFinalizeUnconfirmed || !reflect.DeepEqual(fr.Pending, r.Pending) {
				t.Fatalf("unconfirmed result lost on %s failure: disp=%s reason=%s pending=%t err=%v", method, fr.Disposition, fr.Reason, fr.Pending != nil, err)
			}
			if e.totals(e.job).MeteredPicoUSD != 0 {
				t.Fatal("write before identity verification")
			}
		})
	}
}

func TestSolDeltaFinalizeOldEpoch(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	cs := newChaos(e.st)
	cs.before["AcceptAttemptResult"] = func() error { return errCrash }
	r, err := e.exec(cs, "A", true).RunWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Pending == nil {
		t.Fatal("no pending", err)
	}
	e.expire(e.job.ID)
	if _, err := e.st.RecoverExpired(e.ctx, pa); err != nil {
		t.Fatal(err)
	}
	newWE, err := e.st.NewEpoch(e.ctx, pa, we.WorkKey, model.ReasonGuardSourceChanged, "")
	if err != nil {
		t.Fatal(err)
	}
	if newWE.Epoch == we.Epoch {
		t.Fatal("epoch did not advance")
	}
	x := e.exec(e.st, "B", false)
	for i := 0; i < 2; i++ {
		fr, err := x.Finalize(e.ctx, *r.Pending)
		if !errors.Is(err, model.ErrConflict) || fr.Disposition != DispRefused || fr.Pending != nil || fr.Outcome.WorkEpoch != we {
			t.Fatalf("late finalize: %+v err=%v", fr, err)
		}
		if e.totals(e.job).MeteredPicoUSD != 777 {
			t.Fatal("late accounting lost or doubled")
		}
	}
	if e.gen.count() != 1 {
		t.Fatal("unexpected redispatch")
	}
}
