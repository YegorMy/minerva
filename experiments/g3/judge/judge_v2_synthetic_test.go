package judge_test

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/runner"
)

// G3 judge v2: the synthetic family anchor, the immutable JudgeID -> CasesSHA binding and the
// remaining-attempts budget. Fakes and temporary SQLite/ledger files only.

const bindingKind = "judge-synth-cases"

func freeTransportFail() runner.Completion {
	return apiFail(runner.CodeTransport, basis(runner.BillingFreeProven, runner.EvidenceNoRequest))
}

// casesBackend answers every case of the set with its expected verdict; failFirst[blind] calls of
// a case fail with a free transport error first.
func casesBackend(cases []judge.SyntheticCase, failFirst map[string]int) apiJudge {
	b := newAPIJudge(haikuProfile())
	b.respond = func(blind string, n int) runner.Completion {
		if n <= failFirst[blind] {
			return freeTransportFail()
		}
		for _, c := range cases {
			if c.Packet.BlindID == blind {
				return apiOK(c.Expected)
			}
		}
		return freeTransportFail()
	}
	return b
}

func failAll(cases []judge.SyntheticCase, n int) map[string]int {
	m := map[string]int{}
	for _, c := range cases {
		m[c.Packet.BlindID] = n
	}
	return m
}

type synthEnv struct {
	t     *testing.T
	dir   string
	f     rundb.Funding
	table []byte
}

func newSynthEnv(t *testing.T) *synthEnv {
	return &synthEnv{t: t, dir: t.TempDir(), f: anthropicFunding(t), table: priceTable(t, haikuProfile())}
}

func (e *synthEnv) opts(settings string) judge.RunOptions {
	return apiOpts(e.t, settings, e.f, 20*usd, e.table)
}

// seedLegacy writes a v1-shaped scope (10 cases, no case binding) for the profile `settings`;
// failFirst names how many leading attempts of a blind id fail.
func (e *synthEnv) seedLegacy(settings string, failFirst map[string]int) []judge.SyntheticCase {
	e.t.Helper()
	cases := legacyCases(e.t)
	err := judge.SeedSyntheticForTest(context.Background(), e.dir, casesBackend(cases, failFirst), e.opts(settings),
		judge.SeedOpts{Cases: cases, Dispatch: true})
	if err != nil {
		e.t.Fatalf("seed legacy: %v", err)
	}
	return cases
}

func (e *synthEnv) calls() int {
	st, err := judge.SyntheticStatus(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	return st.Calls
}

// snapshot of every row of the synthetic scope plus the ledger bytes
func (e *synthEnv) snapshot() string {
	e.t.Helper()
	d, err := rundb.OpenReadOnly(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	defer d.Close()
	rows, err := d.Tasks(judge.SyntheticScope)
	if err != nil {
		e.t.Fatal(err)
	}
	var lines []string
	for _, r := range rows {
		atts, _ := d.Attempts(r.TaskID)
		lines = append(lines, fmt.Sprintf("%s|%s|%s|%s|%s|%d", r.TaskID, r.Kind, r.QID, r.RequestSHA, r.State, len(atts)))
	}
	sort.Strings(lines)
	led, _ := os.ReadFile(e.f.LedgerPath)
	return strings.Join(lines, "\n") + "\n--\n" + string(led)
}

func (e *synthEnv) rows(kind string) []rundb.TaskRow {
	e.t.Helper()
	d, err := rundb.OpenReadOnly(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	defer d.Close()
	rows, err := d.Tasks(judge.SyntheticScope)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []rundb.TaskRow
	for _, r := range rows {
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

func (e *synthEnv) run(settings string, b runner.Backend) (judge.SyntheticResult, error) {
	return judge.RunSyntheticMetered(context.Background(), e.dir, b, e.opts(settings))
}

func activeCases(t *testing.T) []judge.SyntheticCase {
	t.Helper()
	cs, err := judge.SyntheticCases()
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// ---- D3: family anchor, binding row ----

func TestJ2BindingRowIsWrittenWithTheMarkerAndIsNotWork(t *testing.T) {
	e := newSynthEnv(t)
	cases := activeCases(t)
	b := casesBackend(cases, nil)
	res, err := e.run(haikuSettings, b)
	if err != nil {
		t.Fatal(err)
	}
	jid := judge.DefaultIdentity([]byte(haikuSettings)).ID()
	if res.Total != 16 || res.Passed != 16 || res.JudgeID != jid || res.CasesSHA != judge.SyntheticCasesSHA() || b.callCount() != 16 {
		t.Fatalf("%+v (%d calls)", res, b.callCount())
	}
	bind := e.rows(bindingKind)
	if len(bind) != 1 {
		t.Fatalf("%d binding rows", len(bind))
	}
	r := bind[0]
	if r.TaskID != "judge-cases/"+string(jid) || r.Scope != judge.SyntheticScope || r.QID != "-" || r.RequestSHA != judge.SyntheticCasesSHA() || r.State != rundb.StateUnrun {
		t.Fatalf("binding row %+v", r)
	}
	if len(e.rows("judge-version")) != 1 || len(e.rows("judge-synth")) != 16 {
		t.Fatal("marker or case rows missing")
	}
	// not work: no attempt, no call, no cost for the binding; status counts only the 16 cases
	d, _ := rundb.OpenReadOnly(e.dir)
	atts, _ := d.Attempts(r.TaskID)
	d.Close()
	st, _ := judge.SyntheticStatus(e.dir)
	if len(atts) != 0 || st.Calls != 16 {
		t.Fatalf("binding row counted as work: %d attempts, %d calls", len(atts), st.Calls)
	}
	// the same pair again is idempotent and sends nothing
	before := e.snapshot()
	again, err := e.run(haikuSettings, b)
	if err != nil || again.Passed != 16 || b.callCount() != 16 || e.snapshot() != before {
		t.Fatalf("replay: %+v %v (%d calls)", again, err, b.callCount())
	}
}

func TestJ2LegacyScopeStaysUsableForTheNewCaseSetAndKeepsItsRows(t *testing.T) {
	e := newSynthEnv(t)
	e.seedLegacy(haikuSettings, nil)
	if e.calls() != 10 {
		t.Fatalf("%d legacy calls", e.calls())
	}
	legacyRows := e.rows("judge-synth")
	led := mustRead(t, e.f.LedgerPath)
	b := casesBackend(activeCases(t), nil)
	res, err := e.run(haikuSettingsReformatted, b) // another judge version, same scope, parent, allocation
	if err != nil {
		t.Fatalf("the v2 case set in the legacy scope: %v", err)
	}
	if res.Total != 16 || res.Passed != 16 || b.callCount() != 16 || e.calls() != 26 {
		t.Fatalf("%+v calls=%d scope=%d", res, b.callCount(), e.calls())
	}
	if strings.Count(mustRead(t, e.f.LedgerPath), `"kind":"allocation"`) != strings.Count(led, `"kind":"allocation"`) {
		t.Error("the allocation was rewritten")
	}
	// the legacy rows are untouched and get no binding afterwards
	after := map[string]rundb.TaskRow{}
	for _, r := range e.rows("judge-synth") {
		after[r.TaskID] = r
	}
	for _, r := range legacyRows {
		if after[r.TaskID] != r {
			t.Errorf("legacy row %s changed", r.TaskID)
		}
	}
	oldJID := judge.DefaultIdentity([]byte(haikuSettings)).ID()
	bindings := e.rows(bindingKind)
	if len(bindings) != 1 || bindings[0].TaskID == "judge-cases/"+string(oldJID) {
		t.Fatalf("a binding was written for the legacy version: %+v", bindings)
	}
	// and the legacy version is still recognised: the v2 set is refused for it
	ob := casesBackend(activeCases(t), nil)
	before := e.snapshot()
	if _, err := e.run(haikuSettings, ob); ident.CodeOf(err) != ident.CodeIdentityDrift || ob.callCount() != 0 || e.snapshot() != before {
		t.Fatalf("legacy judge id with the v2 set: %v (%d calls)", err, ob.callCount())
	}
}

func TestJ2ChangedCaseSetForAKnownJudgeIDIsRefusedBeforeAnyWrite(t *testing.T) {
	cases := map[string]func(t *testing.T, e *synthEnv){
		"legacy marker without binding": func(t *testing.T, e *synthEnv) { e.seedLegacy(haikuSettings, nil) },
		"binding of another case set": func(t *testing.T, e *synthEnv) {
			err := judge.SeedSyntheticForTest(context.Background(), e.dir, newAPIJudge(haikuProfile()), e.opts(haikuSettings),
				judge.SeedOpts{Cases: activeCases(t), BindingSHA: ident.HashBytes([]byte("another case set"))})
			if err != nil {
				t.Fatal(err)
			}
		},
		"binding without its marker": func(t *testing.T, e *synthEnv) {
			err := judge.SeedSyntheticForTest(context.Background(), e.dir, newAPIJudge(haikuProfile()), e.opts(haikuSettings),
				judge.SeedOpts{Cases: activeCases(t), BindingSHA: judge.SyntheticCasesSHA(), NoMarker: true})
			if err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e := newSynthEnv(t)
			setup(t, e)
			before := e.snapshot()
			callsBefore := e.calls()
			b := casesBackend(activeCases(t), nil)
			_, err := e.run(haikuSettings, b)
			if ident.CodeOf(err) != ident.CodeIdentityDrift {
				t.Fatalf("want identity_drift, got %v", err)
			}
			if b.callCount() != 0 || e.calls() != callsBefore || e.snapshot() != before {
				t.Fatalf("a refused run wrote or called: %d calls", b.callCount())
			}
		})
	}
}

func TestJ2SameJudgeIDWithDifferentCasesOrExpectedIsRefused(t *testing.T) {
	e := newSynthEnv(t)
	b := casesBackend(activeCases(t), nil)
	if _, err := e.run(haikuSettings, b); err != nil {
		t.Fatal(err)
	}
	before := e.snapshot()
	raw := mustReadBytes(t, "synthetic.json")
	// flip one expected verdict: same names, same packets, other expectation
	changed := strings.Replace(string(raw), `"expected": "yes"`, `"expected": "no"`, 1)
	if changed == string(raw) {
		t.Fatal("fixture edit did not apply")
	}
	restore := judge.SetSyntheticBytesForTest([]byte(changed))
	defer restore()
	if _, err := e.run(haikuSettings, b); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("changed expected: %v", err)
	}
	if b.callCount() != 16 || e.snapshot() != before {
		t.Fatalf("a refused run wrote or called (%d calls)", b.callCount())
	}
}

// ---- D4 dynamic: remaining admissible attempts ----

func TestJ2BudgetCountsRemainingAttemptsNotThreePerUnfinishedCase(t *testing.T) {
	e := newSynthEnv(t)
	e.seedLegacy(haikuSettings, nil) // 10 recorded attempts of the legacy version
	cases := activeCases(t)
	// register the v2 version without a single call
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := judge.RunSyntheticMetered(ctx, e.dir, casesBackend(cases, nil), e.opts(haikuSettingsReformatted)); err == nil {
		t.Fatal("a cancelled run returned a result")
	}
	// two cases already used two retryable attempts each: recorded 14, remaining 1+1+14*3 = 44, total 58 <= 60
	for _, n := range []string{cases[0].Name, cases[1].Name} {
		if err := judge.ForgeFailedAttemptsForTest(e.dir, casesBackend(cases, nil), e.opts(haikuSettingsReformatted), n, 2, "transport"); err != nil {
			t.Fatal(err)
		}
	}
	if e.calls() != 14 {
		t.Fatalf("%d recorded attempts", e.calls())
	}
	b := casesBackend(cases, nil)
	res, err := e.run(haikuSettingsReformatted, b)
	if err != nil {
		t.Fatalf("a legal resume (58 <= 60) was refused: %v", err)
	}
	if res.Total != 16 || res.Passed != 16 || e.calls() > judge.SyntheticCallsCap {
		t.Fatalf("%+v scope calls %d", res, e.calls())
	}
}

func TestJ2BudgetBoundaryRecordedPlusRemainingAgainstTheCap(t *testing.T) {
	// legacy attempts recorded + 16*3 remaining must not exceed 60: 12 passes, 13 is refused
	fits := func(extra int) (*synthEnv, error, int) {
		e := newSynthEnv(t)
		fail := map[string]int{}
		for i := 0; i < extra; i++ {
			fail[fmt.Sprintf("syn%02d", i%10+1)]++ // never more than 2 failures on one case
		}
		e.seedLegacy(haikuSettings, fail)
		if e.calls() != 10+extra {
			t.Fatalf("legacy recorded %d, want %d", e.calls(), 10+extra)
		}
		b := casesBackend(activeCases(t), failAll(activeCases(t), 0))
		_, err := e.run(haikuSettingsReformatted, b)
		return e, err, b.callCount()
	}
	if _, err, _ := fits(2); err != nil {
		t.Errorf("12 recorded + 48 remaining = 60 was refused: %v", err)
	}
	e, err, calls := fits(3)
	if ident.CodeOf(err) != ident.CodeBudget || calls != 0 {
		t.Fatalf("13 recorded + 48 remaining = 61: %v (%d calls)", err, calls)
	}
	// the refusal wrote nothing: no marker, no binding, no v2 case row
	if len(e.rows("judge-version")) != 1 || len(e.rows(bindingKind)) != 0 || len(e.rows("judge-synth")) != 10 {
		t.Error("a budget refusal registered the version")
	}
}

func TestJ2ExhaustedAndNonRetryableCasesHaveNoRemainingAttempts(t *testing.T) {
	e := newSynthEnv(t)
	e.seedLegacy(haikuSettings, map[string]int{"syn01": 1, "syn02": 1}) // 12 recorded
	cases := activeCases(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := judge.RunSyntheticMetered(ctx, e.dir, casesBackend(cases, nil), e.opts(haikuSettingsReformatted)); err == nil {
		t.Fatal("a cancelled run returned a result")
	}
	// case 0: three retryable failures (exhausted); case 1: a refusal (not on the retry list)
	if err := judge.ForgeFailedAttemptsForTest(e.dir, casesBackend(cases, nil), e.opts(haikuSettingsReformatted), cases[0].Name, 3, "transport"); err != nil {
		t.Fatal(err)
	}
	if err := judge.ForgeFailedAttemptsForTest(e.dir, casesBackend(cases, nil), e.opts(haikuSettingsReformatted), cases[1].Name, 1, "refusal"); err != nil {
		t.Fatal(err)
	}
	// recorded 16, remaining 0+0+14*3 = 42: total 58 <= 60 (3 per unfinished case would say 16+48 = 64)
	b := casesBackend(cases, nil)
	res, err := e.run(haikuSettingsReformatted, b)
	if err != nil {
		t.Fatalf("exhausted and non-retryable cases were charged remaining attempts: %v", err)
	}
	if b.callCount() != 14 || res.Passed != 14 || len(res.Failures) != 2 || e.calls() != 30 {
		t.Fatalf("%+v: %d calls, scope %d", res, b.callCount(), e.calls())
	}
}

func TestJ2ReplayOfAFinishedPairNeedsNoBudgetWhenTheScopeCapIsSpent(t *testing.T) {
	e := newSynthEnv(t)
	e.seedLegacy(haikuSettings, map[string]int{"syn01": 1, "syn02": 1}) // 12 recorded
	cases := activeCases(t)
	// every v2 case fails twice before it answers: 48 attempts, the scope ends exactly at the cap
	b := casesBackend(cases, failAll(cases, 2))
	res, err := e.run(haikuSettingsReformatted, b)
	if err != nil || res.Passed != 16 || e.calls() != judge.SyntheticCallsCap {
		t.Fatalf("%+v %v scope %d", res, err, e.calls())
	}
	before := e.snapshot()
	nb := casesBackend(cases, failAll(cases, 99))
	again, err := e.run(haikuSettingsReformatted, nb)
	if err != nil || again.Passed != 16 || again.JudgeID != res.JudgeID || nb.callCount() != 0 || e.snapshot() != before {
		t.Fatalf("replay with the cap spent: %+v %v (%d calls)", again, err, nb.callCount())
	}
}

// ---- D4 static: the check is "one set fits", not "two sets of the same size fit" ----

// syntheticSetOf is a rubric-less case file of n cases (clones of the legacy ones, renamed).
func syntheticSetOf(t *testing.T, n int) []byte {
	t.Helper()
	var out []map[string]any
	for _, c := range legacyCases(t) {
		out = append(out, map[string]any{"name": c.Name, "category": c.Category, "expected": c.Expected, "packet": packetMap(c.Packet)})
	}
	for i := len(out); i < n; i++ {
		c := legacyCases(t)[i%10]
		p := packetMap(c.Packet)
		p["blind_id"] = fmt.Sprintf("syn%02d", 50+i)
		out = append(out, map[string]any{"name": fmt.Sprintf("%s-clone-%d", c.Name, i), "category": c.Category, "expected": c.Expected, "packet": p})
	}
	raw, err := jsonIndent(out[:n])
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestJ2StaticCheckAcceptsASetThatFitsAndRefusesOneThatDoesNot(t *testing.T) {
	e := newSynthEnv(t)
	for n, wantErr := range map[int]bool{16: false, 20: false, 21: true} {
		restore := judge.SetSyntheticBytesForTest(syntheticSetOf(t, n))
		err := judge.ValidateSynthetic(newAPIJudge(haikuProfile()), e.opts(haikuSettings))
		restore()
		if wantErr {
			if ident.CodeOf(err) != ident.CodeBudget {
				t.Errorf("%d cases (%d attempts > %d): %v", n, 3*n, judge.SyntheticCallsCap, err)
			}
		} else if err != nil {
			t.Errorf("%d cases (%d attempts <= %d) refused: %v", n, 3*n, judge.SyntheticCallsCap, err)
		}
	}
}
