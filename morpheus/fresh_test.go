package morpheus

// RFC-014 P2.2b-b2 RED vectors. Spec: RFC-014-p2-2b-types.md section 2 as amended by 5 and 6,
// -decisions.md B2/B3, -defaults-sol.md "Узкие векторы" (B2/B3 rows), -types-sol-review.md R1-R3,
// RFC-014-p2-2-acceptance-sol.md E07-E16 (Executor and end-to-end parts). Integration tests use the
// real sqlite Store, the fake deterministic Generator (counting calls) and the chaos Store wrapper.
//
// vector                                                              -> test
//
//	E07 preflight mismatch (prompt/schema/profile/price/limits/
//	    explicit retry/nil deps/oversize/reserve): 0 calls, 0 reserves,
//	    nothing captured                                                 TestB2_E07_PreflightRefusesBeforeAnyEffect
//	E07 schema slice mutated after New does not change the request       TestB2_E07_SchemaIsCopiedInNew
//	E07 the request in the backend is the captured input; AttemptID,
//	    TaskID, fingerprint are the durable ones                         TestB2_E07_RequestIsTheCapturedInputAndDurableIdentity
//	E07/B3 budget refusal after capture; a later run reuses the
//	    capture (no recapture)                                           TestB2_E07_BudgetRefusalKeepsCaptureAndItIsReused
//	E08 successful run: one Generate, mapped, nothing applied            TestB2_E08_FreshRunIsOneGenerateAndNothingApplied
//	E08 repeat of a completed run: 0 new calls                           TestB2_E08_RepeatOfCompletedRunDoesNotDispatch
//	E08/B3 concurrent RunWindow: one admission winner, one Generate,
//	    loser busy (same executor, other owner, other job)               TestB2_E08_ConcurrentRunWindowOneWinner
//	E09 duplicate local_id: paid, never selected, RejectAccepted,
//	    replay safe                                                      TestB2_E09_DuplicateLocalIDPaidNeverSelected
//	E09 failed/malformed runner result: spend booked, no selection,
//	    neighbour window completes                                       TestB2_E09_FailedRunnerResultAndNeighbour
//	E10 empty / all_rejected / partial / mapped distinguishable, body
//	    matches metadata, nothing applied                                TestB2_E10_OutcomeClassesAndBody
//	E10 re-encoded body is a RecordMapping replay, not a conflict        TestB2_E10_ReencodedBodyIsReplay
//	E12/B3 failed/unknown/cancelled: no hidden retry, epoch unchanged    TestB2_E12_NoHiddenRetry
//	E13 cancelled ctx during Generate: usage still booked                TestB2_E13_CancelledContextStillBooksUsage
//	E13 heartbeat keeps the lease across a long Generate                 TestB2_E14_HeartbeatKeepsLeaseDuringRun
//	New: auth bound immutably, bad config                                TestB2_New_Validation
//	crash/resume, takeover, finalize, import graph:                      resume_test.go

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"aluna/minerva/extraction"
	"aluna/minerva/model"
	"aluna/minerva/runner"
)

// ------------------------------------------------------------------ E07

func TestB2_E07_PreflightRefusesBeforeAnyEffect(t *testing.T) {
	type tc struct {
		name   string
		metred bool
		mod    func(e *env, c *Config)
		gen    func(e *env) Generator
		class  error
		reason model.ReasonCode
	}
	cases := []tc{
		{name: "prompt bytes differ from the pinned prompt", mod: func(e *env, c *Config) { c.Template.Instructions += " changed" }, class: model.ErrConflict, reason: model.ReasonConfigMismatch},
		{name: "schema differs from the pinned schema", mod: func(e *env, c *Config) {
			c.Template.Schema = []byte(`{"type":"object","properties":{"x":{"type":"string"}},"required":["x"],"additionalProperties":false}`)
		}, class: model.ErrConflict, reason: model.ReasonConfigMismatch},
		{name: "runtime profile differs from the pinned profile", gen: func(e *env) Generator {
			g := &fakeGen{profile: e.gen.profile}
			g.profile.ModelRevision = "r2"
			return g
		}, class: model.ErrConflict, reason: model.ReasonConfigMismatch},
		{name: "hard MaxCost is unsupported", mod: func(e *env, c *Config) { c.Template.Limits.MaxCost = "1.00" }, class: model.ErrInvalid, reason: model.ReasonUnsupportedMode},
		{name: "hard MaxTotalTokens is unsupported", mod: func(e *env, c *Config) { c.Template.Limits.MaxTotalTokens = 10 }, class: model.ErrInvalid, reason: model.ReasonUnsupportedMode},
		{name: "oversized request (input over MaxInputBytes)", mod: func(e *env, c *Config) { c.Template.Limits.MaxInputBytes = 10 }, class: model.ErrInvalid, reason: model.ReasonUnsupportedMode},
		{name: "explicit retry flag", mod: func(e *env, c *Config) { c.Explicit = RetryExplicit }, class: model.ErrInvalid, reason: model.ReasonUnsupportedMode},
		{name: "retry-stale flag", mod: func(e *env, c *Config) { c.Explicit = RetryStale }, class: model.ErrInvalid, reason: model.ReasonUnsupportedMode},
		{name: "no template", mod: func(e *env, c *Config) { c.Template = nil }, class: model.ErrInvalid, reason: model.ReasonUnsupportedMode},
		{name: "metered reserve not computable", metred: true, mod: func(e *env, c *Config) { e.ps.reserveErr = errors.New("no price") }, class: model.ErrConflict, reason: model.ReasonBudgetUnknown},
		{name: "metered reserve is zero", metred: true, mod: func(e *env, c *Config) { e.ps.reserve = 0 }, class: model.ErrConflict, reason: model.ReasonBudgetUnknown},
		{name: "price table differs from the ledger pin", metred: true, mod: func(e *env, c *Config) { e.ps.table = "pt-other" }, class: model.ErrConflict, reason: model.ReasonLedgerPolicyMismatch},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, c.metred)
			we := e.work(0)
			cfg := Config{Owner: "w1", LeaseTTL: time.Minute}
			tm := e.tmpl
			cfg.Template = &tm
			if c.mod != nil {
				c.mod(e, &cfg)
			}
			var g Generator = e.gen
			if c.gen != nil {
				g = c.gen(e)
			}
			x, err := New(pa, e.st, g, e.ps, nil, cfg)
			if err != nil {
				t.Fatal(err)
			}
			r, err := x.RunWindow(e.ctx, e.job.ID, we)
			wantReason(t, err, c.class, c.reason)
			if r.Disposition != DispRefused || r.Reason != c.reason {
				t.Fatalf("result %+v, want refused/%s", r, c.reason)
			}
			if e.gen.count() != 0 || e.count("SELECT count(*) FROM extraction_attempts") != 0 || e.count("SELECT count(*) FROM extraction_ledger") != 0 {
				t.Fatal("a refused preflight made a call, an attempt or a reserve")
			}
			if e.count("SELECT count(*) FROM extraction_captures") != 0 {
				t.Fatal("a refused preflight captured the window")
			}
		})
	}
	t.Run("nil generator and nil price seam", func(t *testing.T) {
		for name, mk := range map[string]func(e *env) (Generator, PriceSeam){
			"no generator":  func(e *env) (Generator, PriceSeam) { return nil, e.ps },
			"no price seam": func(e *env) (Generator, PriceSeam) { return e.gen, nil },
		} {
			e := newEnv(t, false)
			g, ps := mk(e)
			tm := e.tmpl
			x, err := New(pa, e.st, g, ps, nil, Config{Owner: "w1", Template: &tm})
			if err != nil {
				t.Fatalf("%s: New must accept nil live dependencies: %v", name, err)
			}
			_, err = x.RunWindow(e.ctx, e.job.ID, e.work(0))
			wantReason(t, err, model.ErrInvalid, model.ReasonUnsupportedMode)
			if e.count("SELECT count(*) FROM extraction_attempts")+e.count("SELECT count(*) FROM extraction_captures") != 0 {
				t.Fatalf("%s: effects before the refusal", name)
			}
		}
	})
}

func TestB2_E07_SchemaIsCopiedInNew(t *testing.T) {
	e := newEnv(t, false)
	schema := append([]byte(nil), e.tmpl.Schema...)
	tm := e.tmpl
	tm.Schema = append([]byte(nil), schema...)
	x, err := New(pa, e.st, e.gen, e.ps, nil, Config{Owner: "w1", Template: &tm})
	if err != nil {
		t.Fatal(err)
	}
	for i := range tm.Schema { // the caller reuses its buffer after New
		tm.Schema[i] = 'X'
	}
	tm.Instructions = "mutated"
	e.mustRun(x, e.work(0))
	got := e.gen.req(0)
	if string(got.Schema) != string(schema) || got.Instructions != e.tmpl.Instructions {
		t.Fatalf("the request changed after New: instructions %q schema %.20s", got.Instructions, got.Schema)
	}
}

func TestB2_E07_RequestIsTheCapturedInputAndDurableIdentity(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(1)
	x := e.exec(e.st, "w1", true)
	e.mustRun(x, we)
	if e.gen.count() != 1 {
		t.Fatalf("%d Generate calls", e.gen.count())
	}
	req := e.gen.req(0)
	cp, err := e.st.LoadCapture(e.ctx, pa, we)
	if err != nil {
		t.Fatal(err)
	}
	if req.Input != string(cp.Input) || req.Input != string(e.cr.Wires[1]) || shaOf([]byte(req.Input)) != e.cr.Windows[1].WireSHA256 {
		t.Fatal("the backend did not receive the exact captured wire bytes")
	}
	atts := e.attempts(we)
	if len(atts) != 1 || req.TaskID != we.WorkKey || req.AttemptID != atts[0].ID {
		t.Fatalf("identity: task %q attempt %q durable %+v", req.TaskID, req.AttemptID, atts)
	}
	fp, err := runner.Fingerprint(req, e.gen.profile)
	if err != nil || atts[0].Fingerprint != fp {
		t.Fatalf("durable fingerprint %q != fingerprint of the sent request %q (%v)", atts[0].Fingerprint, fp, err)
	}
	if req.Instructions != e.tmpl.Instructions || string(req.Schema) != string(e.tmpl.Schema) {
		t.Fatal("request does not carry the pinned template")
	}
	if cp.WorkKey != we.WorkKey || cp.Window.Key != e.cr.Windows[1].Key {
		t.Fatalf("the executor captured another window: %s", cp.Window.Key)
	}
}

func TestB2_E07_BudgetRefusalKeepsCaptureAndItIsReused(t *testing.T) {
	e := newEnv(t, false)
	tight := e.newJob("ledger-tight", model.BudgetLimits{Mode: model.BudgetSubscription, MaxCalls: model.Cap(1), MaxCallsPerWork: 3})
	cs := newChaos(e.st)
	x := e.exec(cs, "w1", true)
	if r, err := x.RunWindow(e.ctx, tight.ID, e.work(0, tight)); err != nil || r.Disposition != DispDone {
		t.Fatalf("first window: %+v %v", r, err)
	}
	we1 := e.work(1, tight)
	r, err := x.RunWindow(e.ctx, tight.ID, we1)
	wantReason(t, err, model.ErrConflict, model.ReasonBudgetExhausted)
	if r.Disposition != DispRefused || e.gen.count() != 1 {
		t.Fatalf("budget refusal: %+v calls %d", r, e.gen.count())
	}
	before, err := e.st.LoadCapture(e.ctx, pa, we1)
	if err != nil {
		t.Fatalf("the refused window must stay captured: %v", err)
	}
	if n := e.count("SELECT count(*) FROM extraction_attempts WHERE work_key=?", we1.WorkKey); n != 0 {
		t.Fatalf("%d attempts after a budget refusal", n)
	}
	// the same work under a job with budget: the stored capture and guard are used, no recapture
	roomy := e.newJob("ledger-roomy", model.BudgetLimits{Mode: model.BudgetSubscription, MaxCalls: model.Cap(10), MaxCallsPerWork: 3})
	we1b := e.work(1, roomy)
	if we1b != we1 {
		t.Fatalf("work identity moved: %+v vs %+v", we1b, we1)
	}
	capsBefore := cs.n("CaptureWindow")
	x2 := e.exec(cs, "w2", true)
	if r, err := x2.RunWindow(e.ctx, roomy.ID, we1b); err != nil || r.Disposition != DispDone {
		t.Fatalf("second try: %+v %v", r, err)
	}
	if cs.n("CaptureWindow") != capsBefore {
		t.Fatal("the stored capture was recaptured")
	}
	after, _ := e.st.LoadCapture(e.ctx, pa, we1)
	if after.Guard.SHA256() != before.Guard.SHA256() || string(after.Input) != string(before.Input) || e.gen.count() != 2 {
		t.Fatalf("guard or input moved (calls %d)", e.gen.count())
	}
	if string(e.gen.req(1).Input) != string(before.Input) {
		t.Fatal("dispatched bytes are not the stored capture")
	}
}

// ------------------------------------------------------------------ E08

func TestB2_E08_FreshRunIsOneGenerateAndNothingApplied(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	r := e.mustRun(e.exec(e.st, "w1", true), we)
	if e.gen.count() != 1 || r.Outcome.Class != model.OutcomeMapped || r.Outcome.Mapping == nil || r.Outcome.Mapping.ItemsAccepted != 1 {
		t.Fatalf("calls %d outcome %+v", e.gen.count(), r.Outcome)
	}
	if selectedOf(e, we) == "" || e.outcome(we).Class != model.OutcomeMapped {
		t.Fatal("nothing selected or mapped durably")
	}
	tot := e.totals(e.job)
	if tot.MeteredPicoUSD != 777 || tot.OpenReservedPico != 0 {
		t.Fatalf("ledger: %+v", tot)
	}
	e.noApplyRows()
}

func TestB2_E08_RepeatOfCompletedRunDoesNotDispatch(t *testing.T) {
	e := newEnv(t, false)
	we := e.work(0)
	x := e.exec(e.st, "w1", true)
	first := e.mustRun(x, we)
	again := e.mustRun(x, we)
	if e.gen.count() != 1 || again.Outcome.Class != first.Outcome.Class || len(e.attempts(we)) != 1 {
		t.Fatalf("calls %d attempts %d", e.gen.count(), len(e.attempts(we)))
	}
	// even another executor (new lease term) only replays
	e.expire(e.job.ID)
	if r, err := e.exec(e.st, "w2", true).RunWindow(e.ctx, e.job.ID, we); err != nil || r.Disposition != DispDone || e.gen.count() != 1 {
		t.Fatalf("%+v %v calls %d", r, err, e.gen.count())
	}
}

func TestB2_E08_ConcurrentRunWindowOneWinner(t *testing.T) {
	block := func(e *env) (entered chan struct{}, release chan struct{}) {
		entered, release = make(chan struct{}, 4), make(chan struct{})
		e.gen.onRun = func(context.Context, runner.Request) { entered <- struct{}{}; <-release }
		return
	}
	t.Run("same executor", func(t *testing.T) {
		e := newEnv(t, false)
		we := e.work(0)
		x := e.exec(e.st, "w1", true)
		entered, release := block(e)
		var wg sync.WaitGroup
		var a, b RunResult
		var ea, eb error
		wg.Add(1)
		go func() { defer wg.Done(); a, ea = x.RunWindow(e.ctx, e.job.ID, we) }()
		waitEntered(t, entered)
		b, eb = x.RunWindow(e.ctx, e.job.ID, we)
		close(release)
		wg.Wait()
		if ea != nil || a.Disposition != DispDone || eb != nil || b.Disposition != DispBusy || e.gen.count() != 1 {
			t.Fatalf("winner %+v/%v loser %+v/%v calls %d", a, ea, b, eb, e.gen.count())
		}
	})
	t.Run("other owner on the same job", func(t *testing.T) {
		e := newEnv(t, false)
		we := e.work(0)
		entered, release := block(e)
		var wg sync.WaitGroup
		var a RunResult
		x1, x2 := e.exec(e.st, "w1", true), e.exec(e.st, "w2", true)
		wg.Add(1)
		go func() { defer wg.Done(); a, _ = x1.RunWindow(e.ctx, e.job.ID, we) }()
		waitEntered(t, entered)
		b, err := x2.RunWindow(e.ctx, e.job.ID, we)
		close(release)
		wg.Wait()
		if err != nil || b.Disposition != DispBusy || a.Disposition != DispDone || e.gen.count() != 1 {
			t.Fatalf("loser %+v/%v winner %+v calls %d", b, err, a, e.gen.count())
		}
	})
	t.Run("other job on the same work", func(t *testing.T) {
		e := newEnv(t, false)
		we := e.work(0)
		job2 := e.newJob("ledger-2", model.BudgetLimits{Mode: model.BudgetSubscription, MaxCalls: model.Cap(100), MaxCallsPerWork: 3})
		if e.work(0, job2) != we {
			t.Fatal("same window must be the same work")
		}
		entered, release := block(e)
		var wg sync.WaitGroup
		var a RunResult
		x1, x2 := e.exec(e.st, "w1", true), e.exec(e.st, "w2", true)
		wg.Add(1)
		go func() { defer wg.Done(); a, _ = x1.RunWindow(e.ctx, e.job.ID, we) }()
		waitEntered(t, entered)
		b, err := x2.RunWindow(e.ctx, job2.ID, we)
		close(release)
		wg.Wait()
		if err != nil || b.Disposition != DispBusy || a.Disposition != DispDone || e.gen.count() != 1 {
			t.Fatalf("loser %+v/%v winner %+v calls %d", b, err, a, e.gen.count())
		}
	})
}

// waitEntered fails (instead of hanging) when the first worker never reaches Generate; it also
// releases nothing, so the caller's close(release) still runs after Fatal via t.Cleanup order.
func waitEntered(t *testing.T, entered chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first worker never reached Generate")
	}
}

// ------------------------------------------------------------------ E09

func TestB2_E09_DuplicateLocalIDPaidNeverSelected(t *testing.T) {
	e := newEnv(t, true)
	e.gen.always(runner.StatusOK, "good", "dup")
	we := e.work(0)
	x := e.exec(e.st, "w1", true)
	r := e.mustRun(x, we)
	if r.Outcome.Class != model.OutcomeSchemaInvalid || r.Outcome.Reason != model.ReasonSchemaInvalid || r.Outcome.Cause != model.ReasonItemDuplicateID || r.Outcome.OutputSHA256 == "" {
		t.Fatalf("outcome %+v", r.Outcome)
	}
	if selectedOf(e, we) != "" || e.count("SELECT count(*) FROM extraction_mappings") != 0 {
		t.Fatal("a window-fatal output was selected or mapped")
	}
	if tot := e.totals(e.job); tot.MeteredPicoUSD != 777 || e.gen.count() != 1 {
		t.Fatalf("spend not kept: %+v calls %d", tot, e.gen.count())
	}
	// replay: same executor and a pure resume executor; nothing new is written or dispatched
	rows := e.count("SELECT count(*) FROM extraction_window_outcomes")
	e.expire(e.job.ID)
	for _, again := range []RunResult{e.mustRunResume(x, we), e.mustRunResume(e.exec(e.st, "w2", false), we)} {
		if again.Outcome.Class != model.OutcomeSchemaInvalid {
			t.Fatalf("replay outcome %+v", again.Outcome)
		}
	}
	if e.count("SELECT count(*) FROM extraction_window_outcomes") != rows || e.gen.count() != 1 || selectedOf(e, we) != "" {
		t.Fatal("replay changed the durable state")
	}
	e.noApplyRows()
}

func (e *env) mustRunResume(x *Executor, we model.WorkEpoch) RunResult {
	e.t.Helper()
	r, err := x.Resume(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != DispDone {
		e.t.Fatalf("Resume: %+v %v", r, err)
	}
	return r
}

func TestB2_E09_FailedRunnerResultAndNeighbour(t *testing.T) {
	e := newEnv(t, true)
	bad, good := e.work(0), e.work(1)
	e.gen.build = func(req runner.Request) runner.Result {
		if req.TaskID == bad.WorkKey {
			return resultOf(req, runner.StatusFailed, nil) // schema_violation / malformed
		}
		return resultOf(req, runner.StatusOK, outputFor(req, "good"))
	}
	x := e.exec(e.st, "w1", true)
	r := e.mustRun(x, bad)
	if r.Outcome.Class != model.OutcomeFailed || selectedOf(e, bad) != "" {
		t.Fatalf("failed window: %+v", r.Outcome)
	}
	if e.totals(e.job).MeteredPicoUSD != 777 {
		t.Fatalf("usage of a failed attempt must be booked: %+v", e.totals(e.job))
	}
	if r2 := e.mustRun(x, good); r2.Outcome.Class != model.OutcomeMapped {
		t.Fatalf("the neighbour must complete independently: %+v", r2.Outcome)
	}
	if e.gen.count() != 2 {
		t.Fatalf("calls %d", e.gen.count())
	}
}

// ------------------------------------------------------------------ E10

func TestB2_E10_OutcomeClassesAndBody(t *testing.T) {
	type tc struct {
		name  string
		kinds []string
		class model.OutcomeClass
		out   string
		total int
		acc   int
	}
	for _, c := range []tc{
		{"empty", nil, model.OutcomeEmpty, extraction.OutputEmpty, 0, 0},
		{"all rejected", []string{"bad", "bad"}, model.OutcomeAllRejected, extraction.OutputAllRejected, 2, 0},
		{"partial", []string{"good", "bad"}, model.OutcomePartial, extraction.OutputMapped, 2, 1},
		{"mapped", []string{"good", "good"}, model.OutcomeMapped, extraction.OutputMapped, 2, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.gen.always(runner.StatusOK, c.kinds...)
			we := e.work(0)
			r := e.mustRun(e.exec(e.st, "w1", true), we)
			m := r.Outcome.Mapping
			if r.Outcome.Class != c.class || m == nil || m.Outcome != c.out || m.ItemsTotal != c.total || m.ItemsAccepted != c.acc || m.ItemsRejected != c.total-c.acc {
				t.Fatalf("outcome %+v", r.Outcome)
			}
			rec, raw, err := e.st.LoadMapping(e.ctx, pa, we, m.OutputSHA256, m.MapperID)
			if err != nil {
				t.Fatal(err)
			}
			body, err := model.DecodeMappingBody(raw)
			if err != nil || shaOf(raw) != rec.BodySHA256 {
				t.Fatalf("body: %v", err)
			}
			acc := 0
			for _, d := range body.Dispositions {
				if !d.Rejected {
					acc++
				} else if d.Reason == "" {
					t.Fatalf("a rejected disposition without a reason: %+v", d)
				}
			}
			if len(body.Dispositions) != rec.ItemsTotal || len(body.Members) != rec.ItemsAccepted || acc != rec.ItemsAccepted {
				t.Fatalf("body disagrees with metadata: %d members, %d dispositions, %+v", len(body.Members), len(body.Dispositions), rec)
			}
			for _, mm := range body.Members {
				if mm.Member.Key.WorkKey != we.WorkKey || len(mm.Spans) == 0 {
					t.Fatalf("member %+v", mm)
				}
			}
			if err := rec.CheckBody(raw); err != nil || body.Outcome != c.out {
				t.Fatalf("record metadata not derivable from the body: %v (body outcome %s)", err, body.Outcome)
			}
			st := e.detail(we).Work.State
			if c.class == model.OutcomeAllRejected && st != model.WorkRejectedAll || c.class != model.OutcomeAllRejected && st != model.WorkMapped {
				t.Fatalf("work state %s", st)
			}
			e.noApplyRows()
		})
	}
}

func TestB2_E10_ReencodedBodyIsReplay(t *testing.T) {
	e := newEnv(t, false)
	e.gen.always(runner.StatusOK, "good", "bad")
	we := e.work(0)
	r := e.mustRun(e.exec(e.st, "w1", true), we)
	m := *r.Outcome.Mapping
	rec, raw, err := e.st.LoadMapping(e.ctx, pa, we, m.OutputSHA256, m.MapperID)
	if err != nil {
		t.Fatal(err)
	}
	body, err := model.DecodeMappingBody(raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := model.EncodeMappingBody(body)
	if err != nil || string(again) != string(raw) {
		t.Fatalf("a stored body does not re-encode byte for byte: %v", err)
	}
	e.expire(e.job.ID)
	fence, err := e.st.AcquireProcessingLease(e.ctx, pa, e.job.ID, "replayer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.RecordMapping(e.ctx, pa, rec, again, fence); err != nil {
		t.Fatalf("a re-encoded identical body must be a replay: %v", err)
	}
	if e.count("SELECT count(*) FROM extraction_mappings") != 1 {
		t.Fatal("replay wrote a second mapping")
	}
}

// ------------------------------------------------------------------ E12 / E13 / E14

func TestB2_E12_NoHiddenRetry(t *testing.T) {
	for _, st := range []runner.Status{runner.StatusFailed, runner.StatusUnknown, runner.StatusCancelled} {
		t.Run(string(st), func(t *testing.T) {
			e := newEnv(t, false)
			e.gen.always(st)
			we := e.work(0)
			x := e.exec(e.st, "w1", true)
			first, err := x.RunWindow(e.ctx, e.job.ID, we)
			if err != nil {
				t.Fatal(err)
			}
			want := map[runner.Status]model.OutcomeClass{runner.StatusFailed: model.OutcomeFailed, runner.StatusUnknown: model.OutcomeUnknown, runner.StatusCancelled: model.OutcomeCancelled}[st]
			wantDisp := DispDone
			if st == runner.StatusUnknown {
				wantDisp = DispNeedsRecover
			}
			if first.Disposition != wantDisp || first.Outcome.Class != want {
				t.Fatalf("first: %+v", first)
			}
			e.expire(e.job.ID)
			for i, run := range []func() (RunResult, error){
				func() (RunResult, error) { return x.RunWindow(e.ctx, e.job.ID, we) },
				func() (RunResult, error) { return x.Resume(e.ctx, e.job.ID, we) },
				func() (RunResult, error) { return e.exec(e.st, "w2", false).Resume(e.ctx, e.job.ID, we) },
				func() (RunResult, error) { return e.exec(e.st, "w3", true).RunWindow(e.ctx, e.job.ID, we) },
			} {
				r, err := run()
				if err != nil || r.Outcome.Class != want || r.Disposition != wantDisp {
					t.Fatalf("repeat %d: %+v %v", i, r, err)
				}
			}
			d := e.detail(we)
			if e.gen.count() != 1 || len(d.Epochs) != 1 || len(e.attempts(we)) != 1 || e.count("SELECT count(*) FROM extraction_ledger WHERE kind='reserve'") != 1 {
				t.Fatalf("hidden retry: calls %d epochs %d attempts %d", e.gen.count(), len(d.Epochs), len(e.attempts(we)))
			}
		})
	}
}

func TestB2_E13_CancelledContextStillBooksUsage(t *testing.T) {
	e := newEnv(t, true)
	we := e.work(0)
	ctx, cancel := context.WithCancel(e.ctx)
	e.gen.onRun = func(context.Context, runner.Request) { cancel() }
	e.gen.build = func(req runner.Request) runner.Result { return resultOf(req, runner.StatusCancelled, nil) }
	r, err := e.exec(e.st, "w1", true).RunWindow(ctx, e.job.ID, we)
	if err != nil || r.Outcome.Class != model.OutcomeCancelled {
		t.Fatalf("%+v %v", r, err)
	}
	atts := e.attempts(we)
	if len(atts) != 1 || atts[0].Status != "cancelled" || e.totals(e.job).MeteredPicoUSD != 777 {
		t.Fatalf("a cancelled work context must not lose the accounting: %+v %+v", atts, e.totals(e.job))
	}
}

func TestB2_E14_HeartbeatKeepsLeaseDuringRun(t *testing.T) {
	e := newEnv(t, false)
	we := e.work(0)
	e.gen.onRun = func(context.Context, runner.Request) { time.Sleep(900 * time.Millisecond) }
	x := e.exec(e.st, "w1", true, func(c *Config) { c.LeaseTTL = 400 * time.Millisecond; c.Heartbeat = 50 * time.Millisecond })
	r, err := x.RunWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != DispDone || r.Outcome.Class != model.OutcomeMapped {
		t.Fatalf("without a heartbeat the lease (400ms) would have expired during Generate: %+v %v", r, err)
	}
}

func TestB2_New_Validation(t *testing.T) {
	e := newEnv(t, false)
	if _, err := New(model.Auth{}, e.st, nil, nil, nil, Config{Owner: "w"}); err == nil {
		t.Fatal("an empty principal must be refused")
	}
	if _, err := New(pa, nil, nil, nil, nil, Config{Owner: "w"}); err == nil {
		t.Fatal("a nil store must be refused")
	}
	if _, err := New(pa, e.st, nil, nil, nil, Config{}); err == nil {
		t.Fatal("an empty owner must be refused")
	}
	// auth is bound immutably and the store rechecks it: another principal gets nothing
	x, err := New(pb, e.st, nil, nil, nil, Config{Owner: "w"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.Resume(e.ctx, e.job.ID, e.work(0)); !errors.Is(err, model.ErrDenied) && !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("foreign principal: %v", err)
	}
	if e.gen.count() != 0 {
		t.Fatal("a call happened")
	}
}
