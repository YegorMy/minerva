package judge_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/runner"
)

// G3 judge v3: the named synthetic rounds. "" is the legacy round (scope g3-cal-judge-synth, cap 60,
// two judge ids); temporal-v3 is scope g3-cal-judge-synth-r2, cap 48, one judge id. Both use the
// legacy anchor parent and the stage judge-synthetic. Fakes, a real temp SQLite and a real temp ledger.

const (
	roundR2  = "temporal-v3"
	scopeR2  = "g3-cal-judge-synth-r2"
	legacySc = "g3-cal-judge-synth"
)

type roundEnv struct {
	t     *testing.T
	f     rundb.Funding
	table []byte
}

func newRoundEnv(t *testing.T) *roundEnv {
	return &roundEnv{t: t, f: anthropicFunding(t), table: priceTable(t, haikuProfile())}
}

func (e *roundEnv) opts(settings, round string) judge.RunOptions {
	o := apiOpts(e.t, settings, e.f, 20*usd, e.table)
	o.SyntheticRound = round
	return o
}

func (e *roundEnv) run(dir, settings, round string, b runner.Backend) (judge.SyntheticResult, error) {
	return judge.RunSyntheticMetered(context.Background(), dir, b, e.opts(settings, round))
}

func scopesOf(t *testing.T, dir string) []string {
	t.Helper()
	d, err := rundb.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s, err := d.Scopes()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// dbState is every run row, task row, attempt count and the ledger bytes of a run dir.
func dbState(t *testing.T, dir, ledger string) string {
	t.Helper()
	var lines []string
	for _, sc := range scopesOf(t, dir) {
		d, err := rundb.OpenReadOnly(dir)
		if err != nil {
			t.Fatal(err)
		}
		row, _ := d.Run(sc)
		lines = append(lines, fmt.Sprintf("run %s %s %s %d %s", sc, row.AllocationID, row.InstanceID, row.CallsCap, row.AllocationState))
		rows, _ := d.Tasks(sc)
		for _, r := range rows {
			atts, _ := d.Attempts(r.TaskID)
			lines = append(lines, fmt.Sprintf("%s|%s|%s|%s|%d", r.TaskID, r.Kind, r.RequestSHA, r.State, len(atts)))
		}
		d.Close()
	}
	sort.Strings(lines)
	led, _ := os.ReadFile(ledger)
	return strings.Join(lines, "\n") + "\n--\n" + string(led)
}

func callsIn(t *testing.T, dir, scope string) int {
	t.Helper()
	d, err := rundb.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	n, err := d.Calls(scope)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestJ3RoundR2RegistersInTheSameLedgerWithANewAllocationAndTheLegacyParent(t *testing.T) {
	e := newRoundEnv(t)
	cases := activeCases(t)
	legacyDir, r2Dir := t.TempDir(), t.TempDir()
	if _, err := e.run(legacyDir, haikuSettings, "", casesBackend(cases, nil)); err != nil {
		t.Fatal(err)
	}
	b := casesBackend(cases, nil)
	res, err := e.run(r2Dir, haikuSettings, roundR2, b)
	if err != nil || res.Total != 16 || res.Passed != 16 || b.callCount() != 16 {
		t.Fatalf("r2 run: %+v %v (%d calls)", res, err, b.callCount())
	}
	if s := scopesOf(t, r2Dir); len(s) != 1 || s[0] != scopeR2 {
		t.Fatalf("r2 scopes %v", s)
	}
	led := mustRead(t, e.f.LedgerPath)
	if strings.Count(led, `"kind":"allocation"`) != 2 || !strings.Contains(led, `"budget_scope":"`+scopeR2+`"`) || !strings.Contains(led, `"budget_scope":"`+legacySc+`"`) || strings.Count(led, `"stage":"judge-synthetic"`) != 2 {
		t.Fatalf("one ledger, two allocations expected: %s", led)
	}
	dl, _ := rundb.OpenReadOnly(legacyDir)
	d2, _ := rundb.OpenReadOnly(r2Dir)
	defer dl.Close()
	defer d2.Close()
	rl, err1 := dl.Run(legacySc)
	r2, err2 := d2.Run(scopeR2)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if r2.PlanSHA != rl.PlanSHA || r2.CallsCap != 48 || rl.CallsCap != 60 || r2.AllocationID == rl.AllocationID {
		t.Fatalf("parent/cap/allocation: legacy %+v r2 %+v", rl, r2)
	}
}

func TestJ3RoundR2CapIsSharedByItsAttemptsAndAFinishedReplayCallsNothing(t *testing.T) {
	e := newRoundEnv(t)
	cases := activeCases(t)
	dir := t.TempDir()
	// every case fails twice before it answers: 48 attempts = the r2 cap
	b := casesBackend(cases, failAll(cases, 2))
	res, err := e.run(dir, haikuSettings, roundR2, b)
	if err != nil || res.Passed != 16 || callsIn(t, dir, scopeR2) != 48 {
		t.Fatalf("%+v %v scope calls %d", res, err, callsIn(t, dir, scopeR2))
	}
	before := dbState(t, dir, e.f.LedgerPath)
	nb := casesBackend(cases, failAll(cases, 99))
	again, err := e.run(dir, haikuSettings, roundR2, nb)
	if err != nil || again.Passed != 16 || nb.callCount() != 0 || dbState(t, dir, e.f.LedgerPath) != before {
		t.Fatalf("replay: %+v %v (%d calls)", again, err, nb.callCount())
	}
}

func TestJ3RoundR2AllowsOneJudgeIDAndTheLegacyRoundStillAllowsTwo(t *testing.T) {
	e := newRoundEnv(t)
	cases := activeCases(t)
	dir := t.TempDir()
	if _, err := e.run(dir, haikuSettings, roundR2, casesBackend(cases, nil)); err != nil {
		t.Fatal(err)
	}
	before := dbState(t, dir, e.f.LedgerPath)
	b := casesBackend(cases, nil)
	if _, err := e.run(dir, haikuSettingsReformatted, roundR2, b); ident.CodeOf(err) != ident.CodeUsage || b.callCount() != 0 || dbState(t, dir, e.f.LedgerPath) != before {
		t.Fatalf("second judge id in r2: %v (%d calls)", err, b.callCount())
	}
	// legacy: seeded v1 + one v2 amendment is the existing two-version scope (see synthetic_api_test.go)
	ldir := t.TempDir()
	seedV1Synthetic(t, ldir, e.opts(haikuSettings, ""))
	if _, err := e.run(ldir, haikuSettingsReformatted, "", casesBackend(cases, nil)); err != nil {
		t.Fatalf("legacy second version: %v", err)
	}
}

func TestJ3UnknownRoundIsUsageBeforeAnything(t *testing.T) {
	e := newRoundEnv(t)
	dir := filepath.Join(t.TempDir(), "never")
	b := casesBackend(activeCases(t), nil)
	for _, name := range []string{"temporal-v4", "Temporal-V3", "r2", "g3-cal-judge-synth-r2", " "} {
		o := e.opts(haikuSettings, name)
		if err := judge.ValidateSynthetic(b, o); ident.CodeOf(err) != ident.CodeUsage {
			t.Errorf("validate %q: %v", name, err)
		}
		if _, err := judge.RunSyntheticMetered(context.Background(), dir, b, o); ident.CodeOf(err) != ident.CodeUsage {
			t.Errorf("run %q: %v", name, err)
		}
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("an unknown round created the run directory")
	}
	if _, err := os.Stat(e.f.LedgerPath); err == nil {
		t.Error("an unknown round wrote the ledger")
	}
	if b.callCount() != 0 {
		t.Errorf("%d calls", b.callCount())
	}
}

func TestJ3WrongRoundForARunDirIsIdentityDriftWithoutAnyWrite(t *testing.T) {
	e := newRoundEnv(t)
	cases := activeCases(t)
	legacyDir, r2Dir := t.TempDir(), t.TempDir()
	if _, err := e.run(legacyDir, haikuSettings, "", casesBackend(cases, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.run(r2Dir, haikuSettings, roundR2, casesBackend(cases, nil)); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ dir, round string }{"legacy dir, r2 round": {legacyDir, roundR2}, "r2 dir, legacy round": {r2Dir, ""}} {
		before := dbState(t, c.dir, e.f.LedgerPath)
		scopes := fmt.Sprint(scopesOf(t, c.dir))
		b := casesBackend(cases, nil)
		_, err := e.run(c.dir, haikuSettingsReformatted, c.round, b)
		if ident.CodeOf(err) != ident.CodeIdentityDrift || b.callCount() != 0 {
			t.Errorf("%s: %v (%d calls)", name, err, b.callCount())
		}
		if dbState(t, c.dir, e.f.LedgerPath) != before || fmt.Sprint(scopesOf(t, c.dir)) != scopes {
			t.Errorf("%s: run rows, tasks or ledger changed", name)
		}
	}
}

// The first claim of an empty run directory is atomic: two rounds starting together leave exactly
// one scope, and the loser writes no allocation, task or call.
func TestJ3ConcurrentFirstClaimOfTwoRoundsLeavesOneScope(t *testing.T) {
	for i := 0; i < 5; i++ {
		e := newRoundEnv(t)
		cases := activeCases(t)
		dir := t.TempDir()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		bs := []apiJudge{casesBackend(cases, nil), casesBackend(cases, nil)}
		for k, round := range []string{"", roundR2} {
			wg.Add(1)
			go func(k int, round string) {
				defer wg.Done()
				_, errs[k] = e.run(dir, haikuSettings, round, bs[k])
			}(k, round)
		}
		wg.Wait()
		ok := 0
		for k := range errs {
			if errs[k] == nil {
				ok++
			} else if bs[k].callCount() != 0 {
				t.Errorf("round %d lost but sent %d calls", k, bs[k].callCount())
			}
		}
		s := scopesOf(t, dir)
		if ok != 1 || len(s) != 1 {
			t.Fatalf("run %d: %d winners, scopes %v, errors %v", i, ok, s, errs)
		}
		if n := strings.Count(mustRead(t, e.f.LedgerPath), `"kind":"allocation"`); n != 1 {
			t.Fatalf("run %d: %d allocations", i, n)
		}
	}
}
