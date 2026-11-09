package pilotrun

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

const v2HaikuSettings = `{"provider":"claude-cli","binary_path":"/x/bin","model":"haiku","model_revision":"r"}`

func jsonCompletion(payload string) runner.Completion {
	return runner.Completion{Status: runner.StatusOK, Content: []byte(payload), Usage: runner.Usage{InputTokens: i64(60), OutputTokens: i64(30)}, ActualModel: "haiku-x"}
}

// v2Fix is a finished parent run (raw and luna cells answered, terra cells never run: 6 eligible,
// 4 unrun) judged by the old judge, plus a judge v2 run over it with a scripted backend. Nothing
// here calls a model.
type v2Fix struct {
	e    *Env
	v    *JudgeV2
	be   *fakeBE
	root string
	// reportSHA is the hash of the real parent report written by writeParentReport
	reportSHA string
}

// writeParentReport writes the parent's real report.json (built from its answers and old judgments).
func (f *v2Fix) writeParentReport(t *testing.T) {
	t.Helper()
	r, err := f.e.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteReport(filepath.Join(f.e.RunRoot, "report"), r); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(f.e.RunRoot, "report", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	f.reportSHA = sha(b)
}

// newV2Fix builds the parent evidence. oldCalls > 0 caps the old judge's calls (the rest stay
// budget_stopped in the old judgments, i.e. old judge failures).
func newV2Fix(t *testing.T, oldCalls int) *v2Fix {
	t.Helper()
	e, _, haiku := testEnv(t)
	// the pinned judge profile: exact settings bytes, and the ledger pin of the parent budget (an
	// empty historical prefix, so the ledger is pinned by path and by the parent-call accounting)
	e.Settings = map[string][]byte{"haiku": []byte(v2HaikuSettings)}
	e.M.Profiles[1].ProfileSHA256 = sha([]byte(v2HaikuSettings))
	e.M.Budget.LedgerPath, e.M.Budget.LedgerSHA256 = "ledger.jsonl", sha(nil)
	haiku.fn = func(_ int, req runner.Request) runner.Completion {
		if strings.Contains(req.Instructions, "unanswerable") {
			return jsonCompletion(`{"verdict":"No"}`)
		}
		return jsonCompletion(`{"verdict":"Yes"}`)
	}
	ctx := context.Background()
	for _, c := range e.cells() {
		if c.ExtractorProfile != "terra-ex" {
			if err := e.cellAnswers(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	if oldCalls > 0 {
		e.M.Judge.MaxCalls, e.M.Judge.Concurrency = oldCalls, 1
	}
	if _, err := e.RunJudge(ctx); err != nil {
		t.Fatal(err)
	}
	be := &fakeBE{kind: "claude-cli", model: "haiku", fn: func(int, runner.Request) runner.Completion {
		return jsonCompletion(`{"explanation":"ok","verdict":"yes"}`)
	}}
	// the actual backend reports the profile the pinned settings produce
	st, err := runnerconfig.Parse([]byte(v2HaikuSettings))
	if err != nil {
		t.Fatal(err)
	}
	bp, err := runnerconfig.ClaudeCLIProfile(st)
	if err != nil {
		t.Fatal(err)
	}
	be.prof = &bp
	f := &v2Fix{e: e, be: be, root: t.TempDir()}
	f.writeParentReport(t)
	snap, err := e.BuildV2Snapshot(f.reportSHA)
	if err != nil {
		t.Fatal(err)
	}
	f.v = &JudgeV2{Parent: e, Root: filepath.Join(f.root, "v2"), Snap: snap, ParentReportSHA: f.reportSHA, Backend: be, Backoff: []time.Duration{time.Millisecond}}
	id, err := JudgeV2IdentitySHA256()
	if err != nil {
		t.Fatal(err)
	}
	prof, _ := e.profile("haiku")
	f.v.M = pilot.JudgeV2Manifest{Schema: pilot.JudgeV2ManifestSchema, ParentManifestSHA256: e.ManifestSHA, ParentReportSHA256: f.reportSHA,
		Scheduled: len(snap.Entries), Eligible: snap.Eligible(), ProfileID: prof.ID, ProfileSHA256: prof.ProfileSHA256, Model: prof.Model, Label: pilot.JudgeLabel,
		PromptSetSHA256: PromptSetV2SHA256(), InputTemplateSHA256: InputTemplateV2SHA256(), SchemaSHA256: JudgeV2SchemaSHA256(), ParserID: JudgeV2ParserID,
		EnvelopeID: pilot.JudgeV2EnvelopeID, GoldFormatID: pilot.GoldFormatID, RetryPolicyID: pilot.JudgeV2RetryPolicyID, IdentitySHA256: id,
		Stage: pilot.JudgeV2Stage, ParentStage: "judge", Concurrency: 1, MaxAttempts: 3, MaxCalls: pilot.JudgeV2MaxCalls, TimeoutSeconds: 30,
		Build: pilot.BuildPin{BinarySHA256: "bin", SourceRev: "rev"}}
	f.reseal(t)
	return f
}

// reseal re-pins the (possibly mutated) snapshot in the manifest so a test reaches the check it targets.
func (f *v2Fix) reseal(t *testing.T) {
	t.Helper()
	s, err := f.v.Snap.SHA256()
	if err != nil {
		t.Fatal(err)
	}
	f.v.M.SnapshotSHA256, f.v.M.Scheduled, f.v.M.Eligible = s, len(f.v.Snap.Entries), f.v.Snap.Eligible()
	if f.v.M.MaxCalls < f.v.M.Eligible {
		f.v.M.MaxCalls = f.v.M.Eligible
	}
}

func (f *v2Fix) script(fn func(n int, req runner.Request) runner.Completion) { f.be.fn = fn }

func (f *v2Fix) records(t *testing.T) []V2Record {
	t.Helper()
	recs, err := f.v.Records()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	return recs
}

func (f *v2Fix) noCallsNoJournal(t *testing.T) {
	t.Helper()
	if f.be.Calls() != 0 {
		t.Fatalf("a call was made before the refusal: %d", f.be.Calls())
	}
	if _, err := os.Stat(filepath.Join(f.v.Root, "judge-v2")); err == nil {
		t.Fatal("a v2 journal was created before the refusal")
	}
}

// ---- prompts, schema, identity ----

func TestV2PromptsKeepRubricSemanticsAndOneFormatInstruction(t *testing.T) {
	marks := map[string]string{
		pilot.PromptDefault:    "contains only a subset of the information",
		pilot.PromptTemporal:   "off-by-one",
		pilot.PromptUpdate:     "previous information along with an updated answer",
		pilot.PromptPreference: "does not need to reflect all the points",
		pilot.PromptAbstention: "unanswerable",
	}
	for _, id := range judgePromptOrder {
		ins := judgePromptsV2[id]
		if !strings.Contains(ins, strings.ReplaceAll(marks[id], "contains only a subset of the information", "only contains a subset")) && !strings.Contains(ins, marks[id]) {
			t.Errorf("%s lost its rubric semantics (%q)", id, marks[id])
		}
		if !strings.HasSuffix(ins, judgeV2Format) {
			t.Errorf("%s does not end with the shared format instruction", id)
		}
		in := JudgeInputV2(pilot.JudgeRequest{PromptID: id, Question: "q", Gold: "g", Hypothesis: "h"})
		for _, bad := range []string{"Answer yes or no only", "verdict only", "yes or no only"} {
			if strings.Contains(ins, bad) || strings.Contains(in, bad) {
				t.Errorf("%s still carries the v1 formatting tail %q", id, bad)
			}
		}
	}
	if PromptSetV2SHA256() == PromptSetSHA256() || InputTemplateV2SHA256() == "" {
		t.Error("v2 prompt set must be a different pinned set")
	}
	// The v1 judge is untouched.
	if !strings.Contains(judgePrompts[pilot.PromptDefault], "Reply with the verdict only") {
		t.Error("v1 prompts changed")
	}
	a, _ := JudgeV2IdentitySHA256()
	if a == "" || a != mustIdentity(t) {
		t.Error("identity unstable")
	}
}

func mustIdentity(t *testing.T) string {
	t.Helper()
	s, err := JudgeV2IdentitySHA256()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestV2SchemaIsPermissiveForDiagnosticsAndStrictForTheVerdict(t *testing.T) {
	cs, err := runner.CompileSchema(JudgeV2Schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{`{"verdict":"yes"}`, `{"explanation":"x","verdict":"no"}`, `{"verdict":"maybe","explanation":"` + strings.Repeat("y", 3000) + `"}`, `{"verdict":"yes","extra":1}`} {
		if _, code, d := cs.Validate([]byte(ok), JudgeV2MaxOutputBytes); code != "" {
			t.Errorf("%.40s rejected: %s %s", ok, code, d)
		}
	}
	for _, bad := range []string{`{"explanation":"x"}`, `{"verdict":5}`, `{"verdict":"` + strings.Repeat("z", 513) + `"}`, `nope`} {
		if _, code, _ := cs.Validate([]byte(bad), JudgeV2MaxOutputBytes); code == "" {
			t.Errorf("%.40s accepted", bad)
		}
	}
}

// Deterministic format cases: they prove the contract and the fixtures (requests, labels, schema,
// acceptance), not Haiku's accuracy.
func TestV2FormatCases(t *testing.T) {
	cases := []struct {
		name, prompt, label, gold, hyp, reply, want string
	}{
		{"preference uses one preference", pilot.PromptPreference, "Rubric:", "Prefers live music; mention the Denver scene", "Since you loved the Red Rocks concert, try a show there.",
			`{"explanation":"The response recalls and uses the user's concert preference.","verdict":"yes"}`, "yes"},
		{"preference generic personalization", pilot.PromptPreference, "Rubric:", "Prefers live music; mention the Denver scene", "Here are some popular things to do anywhere.",
			`{"explanation":"No personal information is used.","verdict":"no"}`, "no"},
		{"abstention correct", pilot.PromptAbstention, "Explanation:", "The user never said their dog's name", "I do not have enough information in memory to answer this question.",
			`{"explanation":"The model says the information is unavailable.","verdict":"yes"}`, "yes"},
		{"abstention wrong", pilot.PromptAbstention, "Explanation:", "The user never said their dog's name", "Your dog is called Rex.",
			`{"explanation":"The model answers instead of abstaining.","verdict":"no"}`, "no"},
	}
	for _, c := range cases {
		req, ident, err := JudgeCallRequestV2(pilot.JudgeRequest{BlindID: "b1", PromptID: c.prompt, Question: "q?", Gold: c.gold, Hypothesis: c.hyp})
		if err != nil || ident == "" || req.TaskID != "b1" || !strings.Contains(req.Input, c.label) || !strings.Contains(req.Input, c.hyp) {
			t.Fatalf("%s: %v %+v", c.name, err, req)
		}
		if !strings.HasSuffix(req.Instructions, judgeV2Format) || req.Limits.MaxOutputBytes != JudgeV2MaxOutputBytes {
			t.Fatalf("%s: shape", c.name)
		}
		be := &fakeBE{kind: "claude-cli", model: "haiku", fn: func(int, runner.Request) runner.Completion { return jsonCompletion(c.reply) }}
		req.AttemptID = "a1"
		res, _ := runner.Run(context.Background(), be, req)
		if res.Status != runner.StatusOK || !JudgeV2Accept(res) {
			t.Fatalf("%s: %+v", c.name, res)
		}
		env, _ := pilot.ParseJudgeEnvelope(res.Payload)
		if string(pilot.ParseVerdict(env.Verdict)) != c.want || len(env.Diagnostics) != 0 {
			t.Fatalf("%s: %+v", c.name, env)
		}
	}
	if _, _, err := JudgeCallRequestV2(pilot.JudgeRequest{BlindID: "b", PromptID: pilot.PromptDefault, Question: "q", Gold: "g"}); err == nil {
		t.Error("an empty hypothesis was accepted")
	}
}

// ---- parser / executor ----

func TestV2ParsedVerdictIsTerminalWhateverTheExplanationOrOrder(t *testing.T) {
	f := newV2Fix(t, 0)
	replies := []string{`{"verdict":"yes"}`, `{"verdict":"no","explanation":""}`, `{"verdict":"yes","explanation":"` + strings.Repeat("long ", 400) + `"}`,
		`{"verdict":"No.","explanation":"verdict first"}`, `{"explanation":"explanation first","verdict":"yes"}`, `{"verdict":"yes","explanation":7}`}
	f.script(func(n int, _ runner.Request) runner.Completion { return jsonCompletion(replies[(n-1)%len(replies)]) })
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.be.Calls() != 6 {
		t.Fatalf("a parsed verdict was retried over its explanation: %d calls for 6 tasks", f.be.Calls())
	}
	diags := map[string]int{}
	for _, r := range f.records(t) {
		if r.State == pilot.StateUnrun {
			continue
		}
		if r.State != pilot.StateOk || len(r.Attempts) != 1 {
			t.Fatalf("%+v", r)
		}
		for _, d := range r.Diagnostics {
			diags[d]++
		}
	}
	for _, d := range []string{pilot.DiagExplanationMissing, pilot.DiagExplanationEmpty, pilot.DiagExplanationLong, pilot.DiagExplanationType} {
		if diags[d] != 1 {
			t.Errorf("diagnostic %s count %d: %v", d, diags[d], diags)
		}
	}
}

func TestV2MalformedJSONIsRetriedThenParsed(t *testing.T) {
	f := newV2Fix(t, 0)
	var mu sync.Mutex
	seen := map[string]int{}
	f.script(func(_ int, req runner.Request) runner.Completion {
		mu.Lock()
		defer mu.Unlock()
		seen[req.TaskID]++
		if seen[req.TaskID] == 1 {
			return jsonCompletion(`{"verdict": yes`) // malformed
		}
		return jsonCompletion(`{"explanation":"ok","verdict":"no"}`)
	})
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.be.Calls() != 12 {
		t.Fatalf("calls %d, want 12 (6 tasks x 2)", f.be.Calls())
	}
	for _, r := range f.records(t) {
		if r.State == pilot.StateUnrun {
			continue
		}
		if r.State != pilot.StateOk || r.Verdict != pilot.VerdictNo || len(r.Attempts) != 2 || r.Attempts[0].Status != runner.StatusFailed || r.Attempts[0].ErrorCode != "malformed_json" || r.Attempts[0].Received {
			t.Fatalf("%+v", r)
		}
	}
}

func TestV2ThreeProtocolFailuresEndFailedAndNeverMore(t *testing.T) {
	f := newV2Fix(t, 0)
	f.script(func(int, runner.Request) runner.Completion { return jsonCompletion(`not json at all`) })
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.be.Calls() != 18 {
		t.Fatalf("calls %d, want 18 (6 tasks x max 3)", f.be.Calls())
	}
	for _, r := range f.records(t) {
		if r.State == pilot.StateUnrun {
			continue
		}
		if r.State != pilot.StateFailed || r.StopReason != StopProtocolExhausted || len(r.Attempts) != 3 || r.Error != "malformed_json" {
			t.Fatalf("%+v", r)
		}
	}
	// re-running changes nothing: exhausted tasks are not retried
	if _, err := f.v.Run(context.Background()); err != nil || f.be.Calls() != 18 {
		t.Fatalf("resume re-dispatched: %v %d", err, f.be.Calls())
	}
}

func TestV2UnparsedVerdictKeepsRawEvidenceAndIsNotNo(t *testing.T) {
	f := newV2Fix(t, 0)
	f.script(func(int, runner.Request) runner.Completion {
		return jsonCompletion(`{"explanation":"cannot tell","verdict":"maybe"}`)
	})
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.be.Calls() != 18 {
		t.Fatalf("calls %d", f.be.Calls())
	}
	for _, r := range f.records(t) {
		if r.State == pilot.StateUnrun {
			continue
		}
		if r.State != pilot.StateUnparsed || r.Verdict != pilot.VerdictUnparsed || r.RawVerdict != "maybe" || len(r.Attempts) != 3 || r.Attempts[0].RawVerdict != "maybe" || r.Outcome() != "unparsed" {
			t.Fatalf("%+v", r)
		}
	}
	rep, err := f.v.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep.New.Unparsed != 6 || rep.New.Correct != 0 || rep.New.Parsed != 0 || len(rep.NewFailures) != 6 {
		t.Fatalf("%+v", rep.New)
	}
}

func TestV2TransportAndUnknownAreTerminalWithoutRetry(t *testing.T) {
	for name, comp := range map[string]runner.Completion{
		"transport": {Status: runner.StatusFailed, ErrorCode: runner.CodeTransport},
		"http":      {Status: runner.StatusFailed, ErrorCode: runner.CodeHTTPStatus},
		"too large": {Status: runner.StatusOK, Content: []byte(`{"verdict":"yes","explanation":"` + strings.Repeat("a", JudgeV2MaxOutputBytes) + `"}`)},
		"unknown":   {Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome},
	} {
		f := newV2Fix(t, 0)
		f.script(func(int, runner.Request) runner.Completion { return comp })
		if _, err := f.v.Run(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if f.be.Calls() != 6 {
			t.Fatalf("%s: retried a non-protocol failure: %d calls", name, f.be.Calls())
		}
		for _, r := range f.records(t) {
			if r.State == pilot.StateUnrun {
				continue
			}
			want := pilot.StateFailed
			if name == "unknown" {
				want = pilot.StateUnknown
			}
			if r.State != want || len(r.Attempts) != 1 {
				t.Fatalf("%s: %+v", name, r)
			}
		}
		// resume keeps them terminal
		if _, err := f.v.Run(context.Background()); err != nil || f.be.Calls() != 6 {
			t.Fatalf("%s: resume %v %d", name, err, f.be.Calls())
		}
	}
}

func TestV2CallCapIsSeparateAndHasPriorityOverRetries(t *testing.T) {
	f := newV2Fix(t, 0)
	f.v.M.MaxCalls = 6 // exactly the eligible count: no room for retries
	f.reseal(t)
	var mu sync.Mutex
	first := true
	f.script(func(int, runner.Request) runner.Completion {
		mu.Lock()
		defer mu.Unlock()
		if first {
			first = false
			return jsonCompletion(`{broken`) // the very first call needs a retry
		}
		return jsonCompletion(`{"explanation":"e","verdict":"yes"}`)
	})
	rep, err := f.v.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Stopped || rep.StopReason != StopReasonCallCap || f.be.Calls() != 6 {
		t.Fatalf("%+v calls=%d", rep, f.be.Calls())
	}
	var ok, stopped int
	for _, r := range f.records(t) {
		switch r.State {
		case pilot.StateOk:
			ok++
		case pilot.StateBudgetStopped:
			stopped++
			if r.StopReason != pilot.StopCallCap {
				t.Fatalf("%+v", r)
			}
		}
	}
	if ok != 5 || stopped != 1 {
		t.Fatalf("ok=%d stopped=%d", ok, stopped)
	}
	// Resuming under the same cap makes no call and never repeats an accepted verdict.
	if _, err := f.v.Run(context.Background()); err != nil || f.be.Calls() != 6 {
		t.Fatalf("%v %d", err, f.be.Calls())
	}
	rp, err := f.v.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if rp.New.Scheduled != 10 || rp.New.Stopped != 1 || rp.New.Unrun != 4 || rp.Accounting.V2Calls != 6 || rp.Accounting.V2CallCap != 6 {
		t.Fatalf("%+v %+v", rp.New, rp.Accounting)
	}
}

func TestV2ResumeAfterCrashRunsOnlyMissingTasks(t *testing.T) {
	f := newV2Fix(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	var n int
	var mu sync.Mutex
	f.script(func(int, runner.Request) runner.Completion {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n == 3 {
			cancel() // the process is interrupted after the third call returned
		}
		return jsonCompletion(`{"explanation":"e","verdict":"yes"}`)
	})
	_, _ = f.v.Run(ctx)
	done := f.be.Calls()
	if done < 3 || done >= 6 {
		t.Fatalf("interrupt calls %d", done)
	}
	before := f.records(t)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	views, err := ReadTasks(f.v.dir())
	if err != nil {
		t.Fatal(err)
	}
	accepted, interrupted := 0, 0
	for _, tv := range views {
		if tv.Accepted {
			accepted++
		}
		var acc int
		for _, a := range tv.Attempts {
			if a.Accepted {
				acc++
			}
		}
		if acc > 1 || (acc == 1 && len(tv.Attempts) != 1) {
			t.Fatalf("an accepted verdict was repeated: %+v", tv)
		}
		if !tv.Accepted {
			interrupted++ // the in-flight call at the interrupt keeps its non-ok outcome; it is not re-dispatched
		}
	}
	if accepted < 5 || accepted+interrupted != 6 || f.be.Calls() > 7 {
		t.Fatalf("accepted %d interrupted %d calls %d (before %d)", accepted, interrupted, f.be.Calls(), len(before))
	}
	for _, r := range f.records(t) {
		if r.State == pilot.StateFailed || r.State == pilot.StateUnknown {
			if len(r.Attempts) != 1 {
				t.Fatalf("%+v", r)
			}
			continue
		}
		if r.State != pilot.StateOk && r.State != pilot.StateUnrun {
			t.Fatalf("%+v", r)
		}
	}
}

// ---- snapshot / preflight ----

func TestV2SnapshotReflectsEligibleAndUnrunAndLinkage(t *testing.T) {
	f := newV2Fix(t, 0)
	s := f.v.Snap
	if len(s.Entries) != 10 || s.Eligible() != 6 {
		t.Fatalf("entries %d eligible %d", len(s.Entries), s.Eligible())
	}
	if err := f.e.VerifyV2Snapshot(s, f.reportSHA); err != nil {
		t.Fatal(err)
	}
	for _, en := range s.Entries {
		if en.Eligible {
			aid, _ := attemptID(en.ParentTask, en.ParentAttempt)
			if aid != en.ParentAttemptID || en.ParentAttempt < 1 {
				t.Fatalf("linkage %+v", en)
			}
		}
	}
	if len(s.AnswerJournals) != 5 {
		t.Fatalf("journal pins %v", s.AnswerJournals)
	}
}

func TestV2SnapshotNeverReadsHTMLOrAttributionPackets(t *testing.T) {
	f := newV2Fix(t, 0)
	base, _ := f.v.Snap.SHA256()
	for _, p := range []string{"viewer/report.html", "attribution/packet-1.json", "attribution/TAXONOMY.md"} {
		path := filepath.Join(f.e.RunRoot, p)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`<html>{"answer":"FORGED"}</html>`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := f.e.BuildV2Snapshot(f.reportSHA)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.SHA256(); got != base {
		t.Fatal("the snapshot depends on files other than the answer journals")
	}
}

func TestV2PreflightRefusesBadSnapshotsBeforeAnyCall(t *testing.T) {
	mutations := map[string]func(f *v2Fix){
		"missing key": func(f *v2Fix) { f.v.Snap.Entries = f.v.Snap.Entries[1:] },
		"duplicate key": func(f *v2Fix) {
			f.v.Snap.Entries = append(f.v.Snap.Entries, f.v.Snap.Entries[len(f.v.Snap.Entries)-1])
		},
		"foreign key": func(f *v2Fix) {
			f.v.Snap.Entries = append(f.v.Snap.Entries, pilot.V2Entry{Key: pilot.CellKey{Case: "case_zz_zz", Representation: pilot.Raw}, PromptID: pilot.PromptDefault})
			f.v.Snap.SortEntries()
		},
		"changed hypothesis hash": func(f *v2Fix) { f.eligible(0).HypothesisSHA256 = sha([]byte("another answer")) },
		"changed question hash":   func(f *v2Fix) { f.eligible(0).QuestionSHA256 = sha([]byte("another question")) },
		"wrong parent attempt":    func(f *v2Fix) { f.eligible(0).ParentAttempt = 2 },
		"wrong parent attempt id": func(f *v2Fix) { f.eligible(0).ParentAttemptID = "forged" },
		"wrong parent task":       func(f *v2Fix) { f.eligible(0).ParentTask = "forged" },
		"unrun made eligible": func(f *v2Fix) {
			for i := range f.v.Snap.Entries {
				if !f.v.Snap.Entries[i].Eligible {
					en := f.eligible(0)
					f.v.Snap.Entries[i].Eligible, f.v.Snap.Entries[i].ParentTask, f.v.Snap.Entries[i].ParentAttempt = true, en.ParentTask, 1
					f.v.Snap.Entries[i].ParentAttemptID, f.v.Snap.Entries[i].HypothesisSHA256 = en.ParentAttemptID, en.HypothesisSHA256
					f.v.Snap.Entries[i].QuestionSHA256, f.v.Snap.Entries[i].GoldSHA256 = en.QuestionSHA256, en.GoldSHA256
					return
				}
			}
		},
		"changed answer journal": func(f *v2Fix) {
			p := filepath.Join(f.e.answerDir(pilot.Cell{Representation: pilot.Raw}), journalName)
			b, err := os.ReadFile(p)
			if err != nil {
				panic(err)
			}
			if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
				panic(err)
			}
		},
		"changed live question": func(f *v2Fix) {
			ci := f.e.CaseIn[caseIDs[0]]
			ci.Question.Question = "What is my cat's name?"
			f.e.CaseIn[caseIDs[0]] = ci
		},
		"changed live gold": func(f *v2Fix) {
			pi := f.e.Private[caseIDs[0]]
			pi.Gold = "Fido"
			f.e.Private[caseIDs[0]] = pi
		},
		"wrong parent manifest": func(f *v2Fix) { f.e.ManifestSHA = "other" },
		"wrong parent report":   func(f *v2Fix) { f.v.ParentReportSHA = "other" },
	}
	for name, mut := range mutations {
		f := newV2Fix(t, 0)
		mut(f)
		if name != "wrong parent manifest" && name != "wrong parent report" {
			f.reseal(t)
		}
		if _, err := f.v.Run(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		f.noCallsNoJournal(t)
	}
}

func (f *v2Fix) eligible(i int) *pilot.V2Entry {
	for k := range f.v.Snap.Entries {
		if f.v.Snap.Entries[k].Eligible {
			if i == 0 {
				return &f.v.Snap.Entries[k]
			}
			i--
		}
	}
	panic("no eligible entry")
}

func TestV2PreflightRefusesIdentityProfileAndRootMistakes(t *testing.T) {
	mutations := map[string]func(f *v2Fix){
		"input template pin": func(f *v2Fix) { f.v.M.InputTemplateSHA256 = "x" },
		"prompt set pin":     func(f *v2Fix) { f.v.M.PromptSetSHA256 = PromptSetSHA256() }, // the v1 prompts
		"schema pin":         func(f *v2Fix) { f.v.M.SchemaSHA256 = "x" },
		"identity pin":       func(f *v2Fix) { f.v.M.IdentitySHA256 = "x" },
		"parser id":          func(f *v2Fix) { f.v.M.ParserID = "lme-judge-parse/0" },
		"profile sha":        func(f *v2Fix) { f.v.M.ProfileSHA256 = "x" },
		"metered backend":    func(f *v2Fix) { f.v.Backend = &fakeBE{model: "haiku", fn: f.be.fn} },
		"parent root":        func(f *v2Fix) { f.v.Root = f.e.RunRoot },
		"pilot root": func(f *v2Fix) {
			_ = os.MkdirAll(f.v.Root, 0o755)
			_ = os.WriteFile(filepath.Join(f.v.Root, "RUN-pilot.json"), []byte("{}"), 0o644)
		},
		"stage reuse":       func(f *v2Fix) { f.v.M.Stage = "judge" },
		"concurrency 3":     func(f *v2Fix) { f.v.M.Concurrency = 3 },
		"cap above 300":     func(f *v2Fix) { f.v.M.MaxCalls = 301 },
		"manifest/snap":     func(f *v2Fix) { f.v.M.SnapshotSHA256 = "x" },
		"dirty build":       func(f *v2Fix) { f.v.M.Build.Dirty = true },
		"parent report pin": func(f *v2Fix) { f.v.M.ParentReportSHA256 = "x" },
	}
	for name, mut := range mutations {
		f := newV2Fix(t, 0)
		mut(f)
		if _, err := f.v.Run(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if f.be.Calls() != 0 {
			t.Errorf("%s: calls before refusal", name)
		}
	}
}

func TestV2RootIsBoundToOneManifest(t *testing.T) {
	f := newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.v.M.MaxCalls++ // a revised manifest needs a new root
	if _, err := f.v.Run(context.Background()); err == nil {
		t.Fatal("a revised manifest ran on the old root")
	}
	if _, err := f.v.Run(context.Background()); err == nil {
		t.Fatal("still bound")
	}
}

func TestV2DoesNotTouchParentEvidence(t *testing.T) {
	f := newV2Fix(t, 0)
	snap := func() map[string]string {
		out := map[string]string{}
		_ = filepath.WalkDir(f.e.RunRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Base(p) == "ledger.jsonl" || filepath.Base(p) == "LOCK" {
				return nil
			}
			b, _ := os.ReadFile(p)
			out[p] = sha(b)
			return nil
		})
		return out
	}
	before := snap()
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.BuildReport(); err != nil {
		t.Fatal(err)
	}
	after := snap()
	if len(before) == 0 || len(before) != len(after) {
		t.Fatalf("%d vs %d files", len(before), len(after))
	}
	for p, h := range before {
		if after[p] != h {
			t.Errorf("parent file changed: %s", p)
		}
	}
	if _, err := os.Stat(filepath.Join(f.v.Root, "RUN-judge-v2.json")); err != nil {
		t.Fatal(err)
	}
}

func TestV2RequestsAreBlindedAndCarryNoHistory(t *testing.T) {
	f := newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.be.reqs {
		blob := strings.ToLower(r.TaskID + r.AttemptID + r.Instructions + r.Input)
		for _, bad := range []string{"case_zz", "luna", "terra", "extract", "gpt-6", "replicate", "|a|", "|b|", "old verdict", "attribution", "previous judge"} {
			if strings.Contains(blob, bad) {
				t.Fatalf("v2 judge request leaks %q", bad)
			}
		}
		if len(r.Labels) != 0 {
			t.Fatal("labels")
		}
	}
	// the v2 stage has its own ledger scope: the parent judge calls are not reset or consumed
	tot, err := f.e.Ledger.Totals()
	if err != nil {
		t.Fatal(err)
	}
	if tot.SubscriptionStage["judge"].Calls != 6 || tot.SubscriptionStage[pilot.JudgeV2Stage].Calls != 6 {
		t.Fatalf("%+v", tot.SubscriptionStage)
	}
}

// ---- report ----

func TestV2ReportShowsBothDirectionsOldFailuresAndBothPhasesOfAccounting(t *testing.T) {
	f := newV2Fix(t, 4) // the old judge made 4 calls: 2 of 6 eligible rows stay budget_stopped (old failures)
	f.script(func(n int, req runner.Request) runner.Completion {
		if strings.Contains(req.Instructions, "unanswerable") {
			return jsonCompletion(`{"explanation":"abstains correctly","verdict":"yes"}`) // old no -> yes
		}
		if n%2 == 0 {
			return jsonCompletion(`{"explanation":"misses the value","verdict":"no"}`) // old yes -> no
		}
		return jsonCompletion(`{"explanation":"matches","verdict":"yes"}`)
	})
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	rep, err := f.v.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep.Denominator != 10 || rep.Eligible != 6 || rep.Old.Scheduled != 10 || rep.New.Scheduled != 10 || rep.New.Unrun != 4 || rep.Old.Unrun != 4 || len(rep.Rows) != 10 {
		t.Fatalf("%d %d %+v %+v", rep.Denominator, rep.Eligible, rep.Old, rep.New)
	}
	if rep.Old.Stopped != 2 || len(rep.OldFailures) != 2 {
		t.Fatalf("old failures: %+v %v", rep.Old, rep.OldFailures)
	}
	total := 0
	for _, m := range rep.Transitions {
		for _, n := range m {
			total += n
		}
	}
	if total != 6 {
		t.Fatalf("transitions cover %d, want 6 eligible: %v", total, rep.Transitions)
	}
	if len(rep.YesToNo) != rep.Transitions["yes"]["no"] || len(rep.NoToYes) != rep.Transitions["no"]["yes"] || len(rep.NoToYes) == 0 || len(rep.YesToNo) == 0 {
		t.Fatalf("flips: y2n=%v n2y=%v %v", rep.YesToNo, rep.NoToYes, rep.Transitions)
	}
	for _, r := range rep.OldFailures { // old failures carry their new outcome and are not flips
		if r.Old != "budget_stopped" || (r.New != "yes" && r.New != "no") {
			t.Fatalf("%+v", r)
		}
	}
	if len(rep.Cells) != 5 || rep.Cells[0].Old.Scheduled != 2 || rep.Cells[0].New.Scheduled != 2 {
		t.Fatalf("cells %+v", rep.Cells)
	}
	a := rep.Accounting
	if a.ParentCalls != 4 || a.V2Calls != 6 || a.TotalJudgeCalls != 10 || a.V2JournalCalls != 6 || a.V2CallCap != f.v.M.MaxCalls || a.SubscriptionUSD != "unknown" {
		t.Fatalf("%+v", a)
	}
	if _, err := json.Marshal(rep); err != nil {
		t.Fatal(err)
	}
	// reading the report again is stable and read-only
	rep2, err := f.v.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := json.Marshal(rep)
	b2, _ := json.Marshal(rep2)
	if string(b1) != string(b2) {
		t.Fatal("report is not deterministic")
	}
}

func TestV2ReportKeepsEveryKeyWhenNothingRan(t *testing.T) {
	f := newV2Fix(t, 0)
	rep, err := f.v.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep.New.Scheduled != 10 || rep.New.Missing != 6 || rep.New.Unrun != 4 || len(rep.Rows) != 10 || rep.Accounting.V2Calls != 0 {
		t.Fatalf("%+v %+v", rep.New, rep.Accounting)
	}
}

func TestV2PromptSetPinned(t *testing.T) {
	if PromptSetV2SHA256() != "1cbcbfc0178e207e49bff164115204261c0a99675d2f0b60140639198ef9073a" || InputTemplateV2SHA256() != "242f6765aa3ff17f8d3c8af9fac6bf58c7f95dbb191be34014a2d65dac11b540" || JudgeV2SchemaSHA256() != "7ae0fb91ffc9b248ea2a410f894f8dd1f08077de735d39fb30238c034f502104" {
		t.Fatal("judge v2 identity changed: re-pin deliberately")
	}
}
