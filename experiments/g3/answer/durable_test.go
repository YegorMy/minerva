package answer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/runner"
)

func run(t *testing.T, f *fx, b runner.Backend, mod func(*answer.RunOptions)) (answer.RunReport, error) {
	t.Helper()
	o := f.opts()
	if mod != nil {
		mod(&o)
	}
	return answer.Run(context.Background(), f.dir, b, o)
}

func TestG08RunSelectsAndReplaysWithoutTheRunner(t *testing.T) {
	f := newFx(t, fxOpts{})
	f.seal(t)
	b := newFake(f.profile)
	rep, err := run(t, f, b, nil)
	if err != nil || rep.Total != 6 || rep.Accepted != 6 || b.callCount() != 6 {
		t.Fatalf("report %+v calls %d err %v", rep, b.callCount(), err)
	}
	sel, err := answer.Selected(f.dir)
	if err != nil || len(sel) != 6 {
		t.Fatalf("selected %d %v", len(sel), err)
	}
	s := sel[answer.TaskIDFor("raw", "q001")]
	if s.Output.Answer != "synthetic answer" || s.AnswerSHA != s.Output.AnswerSHA() || !s.OutputSHA.Valid() || s.AttemptID == "" {
		t.Fatalf("selected %+v", s)
	}
	if rep.Exposure.SettledPico == 0 || rep.Exposure.OpenReservePico != 0 || rep.Exposure.UnknownReservePico != 0 || rep.Calls != 6 {
		t.Fatalf("accounting %+v", rep)
	}
	// rerun: every task is already final, the runner is never reached
	rep2, err := run(t, f, b, nil)
	if err != nil || rep2.Accepted != 6 || b.callCount() != 6 {
		t.Fatalf("replay called the runner: %+v calls %d %v", rep2, b.callCount(), err)
	}
	sel2, _ := answer.Selected(f.dir)
	if sel2[answer.TaskIDFor("raw", "q001")].AnswerSHA != s.AnswerSHA {
		t.Fatal("selection changed on replay")
	}
	st, err := answer.Status(f.dir)
	if err != nil || st.Accepted != 6 || st.Total != 6 {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestG08SemanticNoAndAbstentionAreNeverRetried(t *testing.T) {
	f := newFx(t, fxOpts{nq: 1, cells: nil})
	f.seal(t)
	b := newFake(f.profile)
	b.respond = func(runner.Request, int) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, Content: okJSON("", true), Usage: usage()}
	}
	rep, err := run(t, f, b, nil)
	if err != nil || rep.Accepted != 2 || b.callCount() != 2 {
		t.Fatalf("abstention retried or lost: %+v calls %d %v", rep, b.callCount(), err)
	}
	sel, _ := answer.Selected(f.dir)
	for _, s := range sel {
		if !s.Output.Abstained {
			t.Fatalf("%+v", s)
		}
	}
}

func TestG08ProtocolErrorRetriesOnceWithTheSameRequest(t *testing.T) {
	f := newFx(t, fxOpts{nq: 1})
	f.seal(t)
	b := newFake(f.profile)
	var mu sync.Mutex
	seen := map[string][]string{}
	b.respond = func(req runner.Request, n int) runner.Completion {
		mu.Lock()
		seen[req.TaskID] = append(seen[req.TaskID], req.AttemptID)
		mu.Unlock()
		if req.TaskID == answer.TaskIDFor("raw", "q001") && n == 1 {
			return runner.Completion{Status: runner.StatusOK, Content: okJSON("x", false, "c999"), Usage: usage()} // invented id
		}
		if req.TaskID == answer.TaskIDFor("memory-terra", "q001") {
			return runner.Completion{Status: runner.StatusOK, Content: okJSON("x", false), Usage: usage()} // never valid
		}
		return runner.Completion{Status: runner.StatusOK, Content: okJSON("fixed", false, "c001"), Usage: usage()}
	}
	rep, err := run(t, f, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Accepted != 1 || rep.ProtocolError != 1 {
		t.Fatalf("report %+v", rep)
	}
	if got := len(seen[answer.TaskIDFor("raw", "q001")]); got != 2 {
		t.Fatalf("raw task made %d calls", got)
	}
	if got := len(seen[answer.TaskIDFor("memory-terra", "q001")]); got != 2 {
		t.Fatalf("always-invalid task made %d calls (cap is 2)", got)
	}
	if b.callCount() != 4 {
		t.Fatalf("calls %d", b.callCount())
	}
	sel, _ := answer.Selected(f.dir)
	s, ok := sel[answer.TaskIDFor("raw", "q001")]
	if !ok || s.Output.Answer != "fixed" {
		t.Fatalf("first protocol-valid answer must be selected: %+v", s)
	}
	if _, ok := sel[answer.TaskIDFor("memory-terra", "q001")]; ok {
		t.Fatal("protocol-invalid output selected")
	}
	// both attempts of the retried task are history; the identical request was resent
	d, _ := rundb.OpenReadOnly(f.dir)
	defer d.Close()
	atts, _ := d.Attempts(answer.TaskIDFor("raw", "q001"))
	if len(atts) != 2 || atts[0].Status != "protocol_error" || atts[1].Status != "accepted" || atts[0].RunnerFP != atts[1].RunnerFP || atts[0].ID == atts[1].ID {
		t.Fatalf("attempts %+v", atts)
	}
	if atts[0].OutputJSON == "" {
		t.Fatal("rejected output not kept for audit")
	}
}

func TestG08TransportRetriesThenUnknownKeepsReserve(t *testing.T) {
	f := newFx(t, fxOpts{nq: 1})
	f.seal(t)
	b := newFake(f.profile)
	var slept []time.Duration
	f.in.Attempts.Backoff = []time.Duration{time.Second}
	b.respond = func(req runner.Request, n int) runner.Completion {
		switch req.TaskID {
		case answer.TaskIDFor("raw", "q001"):
			if n == 1 {
				return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeTransport, Usage: usage()}
			}
			return runner.Completion{Status: runner.StatusOK, Content: okJSON("ok", false, "c001"), Usage: usage()}
		}
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{AdapterAttempts: 1}}
	}
	rep, err := run(t, f, b, func(o *answer.RunOptions) { o.Sleep = func(d time.Duration) { slept = append(slept, d) } })
	if err != nil || rep.Accepted != 1 || rep.Unknown != 1 {
		t.Fatalf("report %+v %v", rep, err)
	}
	if b.callCount() != 3 {
		t.Fatalf("unknown outcome retried: %d calls", b.callCount())
	}
	if rep.Exposure.UnknownReservePico != goodReserve {
		t.Fatalf("unknown outcome released its reserve: %+v", rep.Exposure)
	}
	// a rerun never repeats the unknown task
	if _, err := run(t, f, b, nil); err != nil || b.callCount() != 3 {
		t.Fatalf("rerun calls %d %v", b.callCount(), err)
	}
}

func TestG08CrashBeforeDurableReplyIsUnknownNotNoCall(t *testing.T) {
	f := newFx(t, fxOpts{nq: 2})
	f.seal(t)
	victim := answer.TaskIDFor("memory-terra", "q001")
	b := newFake(f.profile)
	_, err := run(t, f, b, func(o *answer.RunOptions) {
		o.Concurrency = 1
		o.Faults.CrashAfterAdmit = func(id string) bool { return id == victim }
	})
	if !errors.Is(err, answer.ErrSimulatedCrash) {
		t.Fatalf("crash: %v", err)
	}
	callsBefore := b.callCount()
	rep, err := run(t, f, b, nil) // a new process
	if err != nil {
		t.Fatal(err)
	}
	if rep.Unknown != 1 || rep.Accepted != 3 {
		t.Fatalf("report %+v", rep)
	}
	for _, in := range b.inputs[callsBefore:] {
		if in == "" {
			t.Fatal("empty input")
		}
	}
	if b.callCount()-callsBefore != 3 {
		t.Fatalf("resume called the runner %d times; only the 3 never-dispatched tasks may run", b.callCount()-callsBefore)
	}
	if rep.Exposure.UnknownReservePico != goodReserve {
		t.Fatalf("crashed attempt did not keep its reserve: %+v", rep.Exposure)
	}
	if _, ok := mustSelected(t, f)[victim]; ok {
		t.Fatal("unknown task selected")
	}
}

func mustSelected(t *testing.T, f *fx) map[string]answer.SelectedAnswer {
	t.Helper()
	s, err := answer.Selected(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestG08CrashAfterDurableReplyIsReplayedWithoutTheRunner(t *testing.T) {
	f := newFx(t, fxOpts{nq: 2})
	f.seal(t)
	victim := answer.TaskIDFor("memory-terra", "q001")
	b := newFake(f.profile)
	_, err := run(t, f, b, func(o *answer.RunOptions) {
		o.Concurrency = 1
		o.Faults.CrashAfterFinish = func(id string) bool { return id == victim }
	})
	if !errors.Is(err, answer.ErrSimulatedCrash) {
		t.Fatalf("crash: %v", err)
	}
	before := mustSelected(t, f)[victim]
	if before.AttemptID == "" {
		t.Fatal("reply was not durable")
	}
	callsBefore := b.callCount()
	rep, err := run(t, f, b, nil)
	if err != nil || rep.Accepted != 4 || rep.Unknown != 0 {
		t.Fatalf("report %+v %v", rep, err)
	}
	if b.callCount()-callsBefore != 3 {
		t.Fatalf("the accepted task was called again: %d new calls", b.callCount()-callsBefore)
	}
	if after := mustSelected(t, f)[victim]; after.AnswerSHA != before.AnswerSHA || after.AttemptID != before.AttemptID {
		t.Fatal("a lost confirmation changed the selection")
	}
}

func TestG08TwoProcessesNeverDispatchOneTaskTwice(t *testing.T) {
	f := newFx(t, fxOpts{nq: 3})
	f.seal(t)
	b := newFake(f.profile)
	b.hold = 5 * time.Millisecond
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o := f.opts()
			o.Owner = "proc"
			_, _ = answer.Run(context.Background(), f.dir, b, o)
		}()
	}
	wg.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	for in, n := range b.byInput {
		if n > 1 {
			t.Fatalf("one request sent %d times (%.40s)", n, in)
		}
	}
	if b.calls != 6 {
		t.Fatalf("calls %d", b.calls)
	}
}

func TestG08IdentityDriftIsRefusedBeforeAnyCall(t *testing.T) {
	f := newFx(t, fxOpts{nq: 1})
	f.seal(t)
	mods := map[string]func(*answer.RunOptions, *fake){
		"profile bytes": func(o *answer.RunOptions, b *fake) { o.ProfileBytes = []byte(`{"other":1}`) },
		"reserve file": func(o *answer.RunOptions, b *fake) {
			p := b.profile
			o.Reserve = reserveFile(t, p, 65536+answer.FramingBytes, 16000, goodReserve+1)
		},
		"code":    func(o *answer.RunOptions, b *fake) { o.CodeSHA = ident.HashBytes([]byte("code-v2")) },
		"backend": func(o *answer.RunOptions, b *fake) { b.profile.Model = "swapped-model" },
		"query": func(o *answer.RunOptions, b *fake) {
			o.Questions = append([]question.Question{{ID: "q001", Query: "Другой вопрос?"}}, o.Questions[1:]...)
		},
		"no question": func(o *answer.RunOptions, b *fake) { o.Questions = nil },
	}
	for name, mod := range mods {
		b := newFake(f.profile)
		o := f.opts()
		mod(&o, b)
		_, err := answer.Run(context.Background(), f.dir, b, o)
		if ident.CodeOf(err) != ident.CodeIdentityDrift {
			t.Errorf("%s: %v", name, err)
		}
		if b.callCount() != 0 {
			t.Errorf("%s: %d calls before the refusal", name, b.callCount())
		}
	}
	// a tampered plan is refused too
	pf := filepath.Join(f.dir, "PLAN.json")
	if err := os.Chmod(pf, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(pf)
	if err := os.WriteFile(pf, append(raw[:len(raw)-1], []byte(` `+"}")...), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newFake(f.profile)
	if _, err := run(t, f, b, nil); err == nil || b.callCount() != 0 {
		t.Fatalf("tampered plan ran: %v calls %d", err, b.callCount())
	}
}

func TestG08TimeoutAfterDispatchIsUnknown(t *testing.T) {
	f := newFx(t, fxOpts{nq: 1})
	f.in.Attempts.Timeout = 30 * time.Millisecond
	f.seal(t)
	b := newFake(f.profile)
	b.hold = time.Minute
	rep, err := run(t, f, b, nil)
	if err != nil || rep.Unknown != 2 || rep.Accepted != 0 || b.callCount() != 2 {
		t.Fatalf("report %+v calls %d %v", rep, b.callCount(), err)
	}
	if rep.Exposure.UnknownReservePico != 2*goodReserve {
		t.Fatalf("exposure %+v", rep.Exposure)
	}
}

func TestG08CancelThenResumeDispatchesOnlyUnstartedTasks(t *testing.T) {
	f := newFx(t, fxOpts{nq: 3})
	f.seal(t)
	ctx, cancel := context.WithCancel(context.Background())
	b := newFake(f.profile)
	b.respond = func(req runner.Request, n int) runner.Completion {
		if b.callCount() == 2 {
			cancel()
		}
		return runner.Completion{Status: runner.StatusOK, Content: okJSON("a", false, "c001"), Usage: usage()}
	}
	o := f.opts()
	o.Concurrency = 1
	rep, err := answer.Run(ctx, f.dir, b, o)
	if err == nil && rep.Unrun == 0 {
		t.Fatalf("cancel did not stop dispatch: %+v", rep)
	}
	done := b.callCount()
	if done < 2 || done >= 6 {
		t.Fatalf("calls before cancel: %d", done)
	}
	st, err := answer.Status(f.dir)
	if err != nil || st.Accepted+st.Unrun != 6 || st.Unrun == 0 {
		t.Fatalf("status after cancel %+v %v", st, err)
	}
	b.respond = nil
	rep2, err := run(t, f, b, nil)
	if err != nil || rep2.Accepted != 6 || b.callCount() != 6 {
		t.Fatalf("resume %+v calls %d %v", rep2, b.callCount(), err)
	}
	for in, n := range b.byInput {
		if n != 1 {
			t.Fatalf("request sent %d times (%.30s)", n, in)
		}
	}
}

func TestG09SettleThenResumeCallsNothing(t *testing.T) {
	f := newFx(t, fxOpts{nq: 3})
	f.seal(t)
	ctx, cancel := context.WithCancel(context.Background())
	b := newFake(f.profile)
	b.respond = func(req runner.Request, n int) runner.Completion {
		if b.callCount() == 2 {
			cancel()
		}
		return runner.Completion{Status: runner.StatusOK, Content: okJSON("a", false, "c001"), Usage: usage()}
	}
	o := f.opts()
	o.Concurrency = 1
	_, _ = answer.Run(ctx, f.dir, b, o)
	done := b.callCount()
	d, err := rundb.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Settle(answer.DefaultBudgetScope, time.Now()); err != nil {
		t.Fatal(err)
	}
	d.Close()
	rep, err := run(t, f, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.callCount() != done {
		t.Fatalf("calls after settle: %d -> %d", done, b.callCount())
	}
	if rep.BudgetBlocked != 6-done || rep.AllocationState != rundb.AllocClosed {
		t.Fatalf("report %+v (done %d)", rep, done)
	}
}

func TestG08ConcurrencyIsBoundedByThePlan(t *testing.T) {
	f := newFx(t, fxOpts{nq: 5})
	f.seal(t)
	b := newFake(f.profile)
	b.hold = 10 * time.Millisecond
	rep, err := run(t, f, b, func(o *answer.RunOptions) { o.Concurrency = 16 })
	if err != nil || rep.Accepted != 10 {
		t.Fatalf("%+v %v", rep, err)
	}
	if b.max > 2 || b.max < 2 {
		t.Fatalf("max concurrency %d, want 2", b.max)
	}
}

func TestG08RetrievalFailedAndOversizeNeverReachTheRunner(t *testing.T) {
	failed := answer.TaskIDFor("raw", "q001")
	big := answer.TaskIDFor("memory-terra", "q002")
	f := newFx(t, fxOpts{nq: 2, failTask: failed, bigTask: big})
	f.seal(t)
	b := newFake(f.profile)
	rep, err := run(t, f, b, nil)
	if err != nil || rep.Total != 4 || rep.RetrievalFailed != 2 || rep.Accepted != 2 || b.callCount() != 2 {
		t.Fatalf("report %+v calls %d %v", rep, b.callCount(), err)
	}
}
