package pilotrun

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"aluna/minerva/runner"
)

// A recovery/copy mix-up must not turn parent v1 judgments into v2 evidence.
// Both phases intentionally use the same blind IDs, so the ID set alone is insufficient.
func TestV2ReportRejectsParentJournalUnderV2Descriptor(t *testing.T) {
	f := newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := f.v.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if before.New.Correct != 6 || before.Old.Correct != 3 {
		t.Fatalf("unexpected control: old=%d new=%d", before.Old.Correct, before.New.Correct)
	}
	old, err := os.ReadFile(filepath.Join(f.e.judgeDir(), journalName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.v.dir(), journalName), old, 0600); err != nil {
		t.Fatal(err)
	}
	// The frozen parent, v2 descriptor, snapshot, manifest, ledger, and all task IDs
	// remain unchanged. Only the v2 call journal now belongs to the old judge.
	f.v.Backend = nil // offline: no backend, no credentials
	after, reportErr := f.v.BuildReport()
	f.v.Backend = f.be
	_, runErr := f.v.Run(context.Background())
	if runErr == nil || f.be.Calls() != 6 {
		t.Fatalf("resume control must reject mismatched identity without calls: err=%v calls=%d", runErr, f.be.Calls())
	}
	if reportErr == nil {
		t.Fatalf("v1 journal accepted as v2: new correct %d -> %d, parsed=%d, v2 ledger=%d journal=%d; resume correctly rejects: %v", before.New.Correct, after.New.Correct, after.New.Parsed, after.Accounting.V2Calls, after.Accounting.V2JournalCalls, runErr)
	}
}

// The offline report (no backend) keeps working in every valid state, with the identity bound.
func TestV2OfflineReportAcceptsPartialAndStopOnlyJournals(t *testing.T) {
	// partial: interrupted after the third call
	f := newV2Fix(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	n := 0
	f.script(func(int, runner.Request) runner.Completion {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n == 3 {
			cancel()
		}
		return jsonCompletion(`{"explanation":"e","verdict":"yes"}`)
	})
	_, _ = f.v.Run(ctx)
	f.v.Backend = nil
	if rep, err := f.v.BuildReport(); err != nil || rep.Denominator != 10 {
		t.Fatalf("partial run, offline: %v", err)
	}
	if err := f.v.ValidateEvidence(); err != nil {
		t.Fatal(err)
	}

	// stop-only: the cap is reached before any task is accepted
	g := newV2Fix(t, 0)
	g.v.M.MaxCalls = g.v.M.Eligible
	g.reseal(t)
	g.script(func(int, runner.Request) runner.Completion {
		return jsonCompletion(`{broken`)
	})
	if _, err := g.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.v.Backend = nil
	if rep, err := g.v.BuildReport(); err != nil || rep.Denominator != 10 {
		t.Fatalf("stop-only/cap state, offline: %v", err)
	}
}
