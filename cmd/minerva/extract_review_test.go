package main

// P2.4a review vectors: a real runner.Run behind BackendGenerator (not the counting Generator)
// with canonical state checked, and a crash between "mapped" and "applied" through the CLI.

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/runner"
)

type e2eBackend struct{ calls int }

func (b *e2eBackend) Profile() runner.Profile { return cliProfile }
func (b *e2eBackend) Generate(_ context.Context, req runner.Request) runner.Completion {
	b.calls++
	r := e2eOK(req, runner.Cost{Source: runner.CostUnknown})
	return runner.Completion{Status: runner.StatusOK, Content: []byte(r.Payload), Usage: r.Usage}
}

func countRows(t *testing.T, data, q string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestE2ERealRunnerThroughBackendGenerator(t *testing.T) {
	x := newE2E(t)
	be := &e2eBackend{}
	x.deps.Generator = func(string, bool) (morpheus.Generator, error) { return morpheus.BackendGenerator(be), nil }
	rep, err := x.run()
	if err != nil || be.calls != 4 || rep.Status != "ok" || len(rep.Holes) != 0 {
		t.Fatalf("calls=%d err=%v status=%s holes=%+v", be.calls, err, rep.Status, rep.Holes)
	}
	// the claim rests on canonical state, not only on report counts
	if n := countRows(t, x.data, "SELECT count(*) FROM beliefs"); n != 4 {
		t.Fatalf("beliefs=%d", n)
	}
	if n := countRows(t, x.data, "SELECT count(*) FROM belief_evidence"); n != 4 {
		t.Fatalf("evidence=%d", n)
	}
	if n := countRows(t, x.data, "SELECT count(*) FROM request_receipts"); n < 4 {
		t.Fatalf("receipts=%d", n)
	}
	if n := countRows(t, x.data, "SELECT count(*) FROM extraction_attempts WHERE status='ok' AND accepted=1"); n != 4 {
		t.Fatalf("accepted attempts=%d", n)
	}
}

func TestE2ECrashAfterMappedBeforeApplyResumesWithoutGenerating(t *testing.T) {
	x := newE2E(t)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(x.data, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER crash_apply BEFORE INSERT ON beliefs BEGIN SELECT RAISE(ABORT, 'synthetic crash before apply'); END"); err != nil {
		t.Fatal(err)
	}
	rep, err := x.run()
	if codeOf(t, err) != 3 || x.gen.count() != 4 || len(rep.Holes) != 4 {
		t.Fatalf("crashed apply must leave holes: err=%v calls=%d holes=%+v", err, x.gen.count(), rep.Holes)
	}
	for _, h := range rep.Holes {
		if h.Class != "not_applied" || h.Reason == "" {
			t.Fatalf("mapped-not-applied hole must carry a recorded reason: %+v", h)
		}
	}
	if _, err := db.Exec("DROP TRIGGER crash_apply"); err != nil {
		t.Fatal(err)
	}
	// the crashed process held the apply claims: let them (and the job lease) expire
	if _, err := db.Exec("UPDATE extraction_applies SET claim_expires_at='2000-01-01T00:00:00.000000000Z'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE extraction_jobs SET lease_expires_at='2000-01-01T00:00:00.000000000Z'"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	out, err := x.do("extract", "resume", "--space", "a", "--job", onlyJobID(t, x.data))
	var after report.Report
	oneJSON(t, out, &after)
	if err != nil || x.gen.count() != 4 || after.Status != "ok" || len(after.Holes) != 0 {
		t.Fatalf("resume: err=%v calls=%d status=%s holes=%+v", err, x.gen.count(), after.Status, after.Holes)
	}
	if n := countRows(t, x.data, "SELECT count(*) FROM beliefs"); n != 4 {
		t.Fatalf("beliefs=%d", n)
	}
}
