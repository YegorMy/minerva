package pilotrun

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/extract"
	"aluna/minerva/experiments/longmemeval/pilot"
)

// pinnedLedger creates <root>/.hive-workspace/lme-budget/ledger.jsonl with one settled spend and
// points the environment's manifest budget at its exact content.
func pinnedLedger(t *testing.T, e *Env) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), filepath.FromSlash(pilot.LedgerPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	l := artifact.OpenLedger(path)
	res := artifact.Reservation{ReservationID: "r1", Stage: "dev", Provider: "openai", Model: "gpt-6-luna", RunID: "run", AttemptID: "a1", Amount: artifact.MustMoney("1.5")}
	if err := l.Reserve(res, artifact.MustMoney("100")); err != nil {
		t.Fatal(err)
	}
	if err := l.Settle("r1", artifact.MustMoney("1.25")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	e.Ledger = l
	e.M.Budget.LedgerPath, e.M.Budget.LedgerSHA256, e.M.Budget.SpentBefore = pilot.LedgerPath, sha(raw), 1_250_000_000
	return path
}

func TestLedgerPinAcceptsAppendedResumeAndRejectsSubstitutes(t *testing.T) {
	e, _, _ := testEnv(t)
	path := pinnedLedger(t, e)
	if err := e.checkLedgerPin(); err != nil {
		t.Fatalf("exact pinned ledger rejected: %v", err)
	}
	res := artifact.Reservation{ReservationID: "r2", Stage: "answer", Provider: "openai", Model: "gpt-6-luna", RunID: "run", AttemptID: "a2", Amount: artifact.MustMoney("0.5")}
	if err := e.Ledger.Reserve(res, artifact.MustMoney("100")); err != nil {
		t.Fatal(err)
	}
	if err := e.checkLedgerPin(); err != nil {
		t.Fatalf("a legitimately appended ledger must pass on resume: %v", err)
	}
	orig, _ := os.ReadFile(path)

	// fresh ledger at the right place, truncated ledger, edited history
	writeFile(t, path, nil)
	if err := e.checkLedgerPin(); err == nil {
		t.Error("fresh/empty ledger accepted")
	}
	lines := strings.SplitAfter(string(orig), "\n")
	writeFile(t, path, []byte(lines[0]))
	if err := e.checkLedgerPin(); err == nil {
		t.Error("truncated ledger accepted")
	}
	writeFile(t, path, []byte(strings.Replace(string(orig), "1.25", "1.20", 1)))
	if err := e.checkLedgerPin(); err == nil {
		t.Error("edited history accepted")
	}
	writeFile(t, path, orig)
	e.M.Budget.SpentBefore++
	if err := e.checkLedgerPin(); err == nil || !strings.Contains(err.Error(), "records") {
		t.Errorf("mismatching recorded spend accepted: %v", err)
	}
	e.M.Budget.SpentBefore--

	// the same bytes at an unpinned path
	other := filepath.Join(t.TempDir(), "ledger.jsonl")
	writeFile(t, other, orig)
	e.Ledger = artifact.OpenLedger(other)
	if err := e.checkLedgerPin(); err == nil {
		t.Error("a copy at another path accepted")
	}
}

func testFreeze(t *testing.T, ledger string) string {
	t.Helper()
	dir := t.TempDir()
	ref := func(rel string) extract.FileRef {
		p, err := filepath.Abs(filepath.Join("../../e1/extract/testdata", rel))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return extract.FileRef{Path: p, SHA256: sha(b)}
	}
	settings := filepath.Join(dir, "settings.json")
	writeFile(t, settings, []byte(`{}`))
	f := extract.Freeze{Schema: extract.FreezeSchema, Stage: "extract:luna-ex", PriceKey: "openai/gpt-6-luna", BackendProfileID: "luna-ex",
		RunnerSettings: extract.FileRef{Path: settings, SHA256: sha([]byte(`{}`))},
		Prompts:        extract.Prompts{Common: ref("frozen/common.txt"), ArmA: ref("frozen/prompt-A.txt"), ArmB: ref("frozen/prompt-B.txt")},
		ResponseSchema: ref("frozen/schema.json"), InputFormat: ref("frozen/input-format.md"), PriceTable: ref("price-table.json"),
		AttemptPolicy: extract.AttemptPolicy{MaxAttemptsPerTask: 3}, Limits: extract.CallLimits{TimeoutMS: 1000, MaxOutputTokens: 1000},
		Budget: extract.Budget{LedgerPath: ledger, CeilingUSD: "100"}}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "freeze.json")
	writeFile(t, p, b)
	if _, err := extract.LoadFreeze(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckFreezeBindsTheExactLedgerFile(t *testing.T) {
	e, _, _ := testEnv(t)
	c := pilot.Cell{Representation: pilot.A, ExtractorProfile: "luna-ex"}
	other := filepath.Join(t.TempDir(), filepath.Base(e.Ledger.Path))
	e.FreezePath = map[pilot.Cell]string{c: testFreeze(t, other)}
	err := e.checkFreeze(c, "extract:luna-ex")
	if err == nil || !strings.Contains(err.Error(), "another ledger") {
		t.Fatalf("same basename in another directory must be refused: %v", err)
	}
	// a symlinked alias of the real ledger is the same file
	link := filepath.Join(t.TempDir(), "alias.jsonl")
	if err := os.WriteFile(e.Ledger.Path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.Ledger.Path, link); err != nil {
		t.Fatal(err)
	}
	e.FreezePath[c] = testFreeze(t, link)
	if err := e.checkFreeze(c, "extract:luna-ex"); err != nil && strings.Contains(err.Error(), "ledger") {
		t.Fatalf("an alias of the same ledger file must be accepted: %v", err)
	}
}

func TestCheckProfilesRejectsDeclaredVersusActualMismatch(t *testing.T) {
	e, _, _ := testEnv(t)
	good := func() {
		for _, p := range e.M.Profiles {
			e.Settings[p.ID] = nil
		}
	}
	_ = good
	for name, mutate := range map[string]func(*pilot.ModelProfile){
		"model":   func(p *pilot.ModelProfile) { p.Model = pilot.ModelTerra },
		"effort":  func(p *pilot.ModelProfile) { p.Effort = "low" },
		"backend": func(p *pilot.ModelProfile) { p.Backend = pilot.BackendCLI },
	} {
		e2, _, _ := testEnv(t)
		e2.Settings = map[string][]byte{}
		for i := range e2.M.Profiles {
			sb := []byte("s-" + e2.M.Profiles[i].ID)
			e2.Settings[e2.M.Profiles[i].ID] = sb
			e2.M.Profiles[i].ProfileSHA256 = sha(sb)
		}
		mutate(&e2.M.Profiles[0])
		if err := e2.checkProfiles(); err == nil {
			t.Errorf("%s mismatch accepted", name)
		}
	}
}
