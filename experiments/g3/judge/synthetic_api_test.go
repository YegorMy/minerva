package judge_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/runner"
)

// Follow-up delta d: the G12 synthetic critical cases on the real judge go through the same
// metered admission and funding as judge run. Fakes only.

func synthOpts(t testing.TB, settings string, capPico int64, table []byte) judge.RunOptions {
	t.Helper()
	return apiOpts(t, settings, anthropicFunding(t), capPico, table)
}

// synthBackend answers every case by its blind id; flip names cases answered wrongly.
func synthBackend(t testing.TB, flip map[string]bool) apiJudge {
	t.Helper()
	cases, err := judge.SyntheticCases()
	if err != nil {
		t.Fatal(err)
	}
	b := newAPIJudge(haikuProfile())
	b.respond = func(blind string, n int) runner.Completion {
		for _, c := range cases {
			if c.Packet.BlindID == blind {
				v := c.Expected
				if flip[c.Name] {
					v = map[string]string{"yes": "no", "no": "yes"}[v]
				}
				return apiOK(v)
			}
		}
		return apiFail(runner.CodeTransport, basis(runner.BillingUncertain, runner.EvidenceHTTPErrorUnproven))
	}
	return b
}

func TestSyntheticMeteredBindsJudgeAndCases(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	o := synthOpts(t, haikuSettings, 20*usd, table)
	b := synthBackend(t, nil)
	dir := t.TempDir()
	res, err := judge.RunSyntheticMetered(context.Background(), dir, b, o)
	if err != nil {
		t.Fatal(err)
	}
	cases, _ := judge.SyntheticCases()
	if !res.Run || res.Total != len(cases) || res.Passed != len(cases) || len(res.Failures) != 0 || res.SemanticClaim {
		t.Fatalf("%+v", res)
	}
	if res.JudgeID != judge.DefaultIdentity([]byte(haikuSettings)).ID() || res.CasesSHA != judge.SyntheticCasesSHA() || res.CasesSHA == "" {
		t.Fatalf("result not bound: %+v", res)
	}
	if b.callCount() != len(cases) {
		t.Fatalf("%d calls for %d cases", b.callCount(), len(cases))
	}
	raw, _ := os.ReadFile(o.Funding.LedgerPath)
	if strings.Count(string(raw), `"kind":"allocation"`) != 1 || !strings.Contains(string(raw), `"stage":"judge-synthetic"`) || !strings.Contains(string(raw), `"budget_scope":"g3-cal-judge-synth"`) {
		t.Fatalf("ledger: %s", raw)
	}
	// the synthetic scope has its own small calls cap and is metered like the judge
	st, err := judge.SyntheticStatus(dir)
	if err != nil || st.CallsCap != judge.SyntheticCallsCap || st.Calls != len(cases) || st.Funding != "anthropic" || st.Exposure == nil || st.Exposure.SettledPico <= 0 || st.Exposure.UnknownReservePico != 0 {
		t.Fatalf("synthetic scope %+v %v", st, err)
	}
	// restart: the same call replays, nothing is sent again, the same result comes back
	again, err := judge.RunSyntheticMetered(context.Background(), dir, b, o)
	if err != nil || b.callCount() != len(cases) || again.Passed != res.Passed || again.JudgeID != res.JudgeID {
		t.Fatalf("resume: %+v %v (%d calls)", again, err, b.callCount())
	}
}

func TestSyntheticMeteredReportsFlippedAndRefusedCasesByName(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	cases, _ := judge.SyntheticCases()
	b := synthBackend(t, map[string]bool{cases[0].Name: true})
	// another case is refused by the model: a failure of that case, never a verdict, never retried
	inner := b.respond
	b.respond = func(blind string, n int) runner.Completion {
		if blind == cases[1].Packet.BlindID {
			return apiRefusalFree()
		}
		return inner(blind, n)
	}
	res, err := judge.RunSyntheticMetered(context.Background(), t.TempDir(), b, synthOpts(t, haikuSettings, 20*usd, table))
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed != len(cases)-2 || len(res.Failures) != 2 || res.Failures[0] != cases[0].Name || res.Failures[1] != cases[1].Name {
		t.Fatalf("%+v", res)
	}
	if b.callCount() != len(cases) {
		t.Fatalf("%d calls: a refusal must not be retried", b.callCount())
	}
}

func TestSyntheticMeteredAdmissionRefusalSendsNothingAndWritesNoResult(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	b := newAPIJudge(p)
	b.respond = func(string, int) runner.Completion {
		return apiFail(runner.CodeHTTPStatus, basis(runner.BillingUncertain, runner.EvidenceHTTPErrorUnproven))
	}
	o := synthOpts(t, haikuSettings, reserveOf(t, p)+reserveOf(t, p)/2, table)
	o.Concurrency = 1
	res, err := judge.RunSyntheticMetered(context.Background(), t.TempDir(), b, o)
	if err == nil || res.Run || res.Total != 0 {
		t.Fatalf("an incomplete run produced a result: %+v %v", res, err)
	}
	if b.callCount() != 1 {
		t.Fatalf("%d calls with room for one reserve", b.callCount())
	}
}

func TestSyntheticMeteredValidatesFundingFirst(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	for name, mut := range map[string]func(o *judge.RunOptions){
		"no funding":  func(o *judge.RunOptions) { o.Funding.Source = "" },
		"no cap":      func(o *judge.RunOptions) { o.StageCapPico = 0 },
		"no table":    func(o *judge.RunOptions) { o.PriceTable = nil },
		"cli profile": func(o *judge.RunOptions) { o.ProfileBytes = []byte(`{"profile":"haiku"}`) },
		"cap < reserve": func(o *judge.RunOptions) {
			o.StageCapPico = reserveOf(t, p) - 1
		},
	} {
		o := synthOpts(t, haikuSettings, 20*usd, table)
		mut(&o)
		b := synthBackend(t, nil)
		if _, err := judge.RunSyntheticMetered(context.Background(), t.TempDir(), b, o); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if b.callCount() != 0 {
			t.Errorf("%s: %d calls", name, b.callCount())
		}
		if name != "no funding" && name != "cli profile" {
			if _, err := os.Stat(o.Funding.LedgerPath); err == nil {
				t.Errorf("%s: wrote the ledger", name)
			}
		}
	}
}

// seedV1Synthetic writes the original judge's scope the way the v1 code did: ten cases, no case
// binding. Two v2-sized (16-case) versions cannot share the 60-attempt cap in the worst case
// (16 + 3*16 > 60), so the original version is the legacy one and the amendment the v2 set.
func seedV1Synthetic(t *testing.T, dir string, o judge.RunOptions) {
	t.Helper()
	cases := legacyCases(t)
	err := judge.SeedSyntheticForTest(context.Background(), dir, casesBackend(cases, nil), o, judge.SeedOpts{Cases: cases, Dispatch: true})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSyntheticMeteredTwoJudgesShareTheScopeCap(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	f := anthropicFunding(t)
	dir := t.TempDir()
	seedV1Synthetic(t, dir, apiOpts(t, haikuSettings, f, 20*usd, table))
	o := apiOpts(t, haikuSettingsReformatted, f, 20*usd, table)
	res, err := judge.RunSyntheticMetered(context.Background(), dir, synthBackend(t, nil), o)
	if err != nil || res.JudgeID != judge.DefaultIdentity([]byte(haikuSettingsReformatted)).ID() || res.Total != 16 || res.Passed != 16 {
		t.Fatalf("amendment: %+v %v", res, err)
	}
	st, _ := judge.SyntheticStatus(dir)
	if st.Calls != 26 || st.CallsCap != judge.SyntheticCallsCap {
		t.Fatalf("%+v", st)
	}
}

// ---- calibrate binds the synthetic result to the final judge ----

func calibrateWith(t *testing.T, w *world, plan judge.JudgePlan, syn judge.SyntheticResult) error {
	t.Helper()
	plan, err := judge.SelectO2(plan, w.meta(plan), judge.O2Policy{N: 6}, key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = judge.Calibrate(judge.CalibrationInput{Plan: plan, Sample: plan.O2, Meta: w.meta(plan), Synthetic: syn})
	return err
}

func TestCalibrateRefusesAForeignOrUnboundSyntheticResult(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 3, haikuSettings)
	plan, _ := pricedPlan(t, w, p, table)
	cases, _ := judge.SyntheticCases()
	good := judge.SyntheticResult{Run: true, Total: len(cases), Passed: len(cases), JudgeID: plan.Judge.ID(), CasesSHA: judge.SyntheticCasesSHA()}
	if err := calibrateWith(t, w, plan, good); err != nil {
		t.Fatalf("a bound result of this judge: %v", err)
	}
	other := good
	other.JudgeID = judge.DefaultIdentity([]byte(sonnetSettings)).ID()
	wrongCases := good
	wrongCases.CasesSHA = ident.HashBytes([]byte("another case set"))
	short := good
	short.Total, short.Passed = len(cases)-1, len(cases)-1
	unbound := judge.SyntheticResult{Run: true, Total: len(cases), Passed: len(cases)}
	for name, syn := range map[string]judge.SyntheticResult{"another judge": other, "another case set": wrongCases, "fewer cases than the set": short, "unbound (API judge)": unbound} {
		if err := calibrateWith(t, w, plan, syn); ident.CodeOf(err) != ident.CodeIdentityDrift {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a result that never ran carries no binding and simply fails the gate
	if err := calibrateWith(t, w, plan, judge.SyntheticResult{}); err != nil {
		t.Errorf("a result that did not run: %v", err)
	}
	// the legacy CLI judge keeps accepting unbound results, but not results bound to another judge
	wc := newWorld(t, 3)
	cplan, _ := wc.build(t)
	if err := calibrateWith(t, wc, cplan, unbound); err != nil {
		t.Errorf("legacy unbound result: %v", err)
	}
	if err := calibrateWith(t, wc, cplan, good); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Errorf("an API judge's result accepted for the CLI judge: %v", err)
	}
}

// Decision §4: one amendment at most. The synthetic scope mirrors the judge scope: the original
// judge and one amendment, a third judge id in the same run dir is refused before any write or call.
func TestSyntheticMeteredThirdJudgeVersionIsRefused(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	f := anthropicFunding(t)
	dir := t.TempDir()
	seedV1Synthetic(t, dir, apiOpts(t, haikuSettings, f, 20*usd, table))
	if _, err := judge.RunSyntheticMetered(context.Background(), dir, synthBackend(t, nil), apiOpts(t, haikuSettingsReformatted, f, 20*usd, table)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(f.LedgerPath)
	b := synthBackend(t, nil)
	third := haikuSettings + " "
	_, err := judge.RunSyntheticMetered(context.Background(), dir, b, apiOpts(t, third, f, 20*usd, table))
	if ident.CodeOf(err) != ident.CodeUsage || b.callCount() != 0 {
		t.Fatalf("third version: %v (%d calls)", err, b.callCount())
	}
	if after, _ := os.ReadFile(f.LedgerPath); string(after) != string(before) {
		t.Fatal("a refused third version wrote the ledger")
	}
	st, _ := judge.SyntheticStatus(dir)
	if st.Calls != 26 {
		t.Fatalf("calls %d", st.Calls)
	}
	// the known amendment still replays; the legacy version is bound to the v1 case set and is not rerun with the v2 one
	if _, err := judge.RunSyntheticMetered(context.Background(), dir, synthBackend(t, nil), apiOpts(t, haikuSettingsReformatted, f, 20*usd, table)); err != nil {
		t.Fatalf("known version: %v", err)
	}
	if _, err := judge.RunSyntheticMetered(context.Background(), dir, synthBackend(t, nil), apiOpts(t, haikuSettings, f, 20*usd, table)); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("the legacy version with the v2 set: %v", err)
	}
}

// D3: registration happens under the run lease; a loser writes no marker, task or allocation.
func TestSyntheticMeteredLosingRegistrationWritesNothing(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	f := anthropicFunding(t)
	dir := t.TempDir()
	if _, err := judge.RunSyntheticMetered(context.Background(), dir, synthBackend(t, nil), apiOpts(t, haikuSettings, f, 20*usd, table)); err != nil {
		t.Fatal(err)
	}
	holder, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := holder.Lease(judge.SyntheticScope, "other-process", 10*60e9, t0); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		d, _ := rundb.OpenReadOnly(dir)
		defer d.Close()
		rows, _ := d.Tasks(judge.SyntheticScope)
		return len(rows)
	}
	before, ledgerBefore := count(), mustRead(t, f.LedgerPath)
	b := synthBackend(t, nil)
	if _, err := judge.RunSyntheticMetered(context.Background(), dir, b, apiOpts(t, haikuSettingsReformatted, f, 20*usd, table)); !errors.Is(err, rundb.ErrLeaseHeld) {
		t.Fatalf("lease held elsewhere: %v", err)
	}
	if b.callCount() != 0 || count() != before || mustRead(t, f.LedgerPath) != ledgerBefore {
		t.Fatalf("a losing registration wrote: %d tasks (was %d), %d calls", count(), before, b.callCount())
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
