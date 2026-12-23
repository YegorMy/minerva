package morpheus

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/report"
)

// A pre-v10 Driver could stop after the first work while its full observed plan
// remained in progress. Reopening must not silently turn that into a complete job.
func TestSolP24NewMigrationMustNotEraseUnknownDenominator(t *testing.T) {
	e := newEnv(t, false)
	st := &solP24StopSecond{DriverStore: e.st}
	ex := e.exec(st, "sol-migrate", true, func(c *Config) { c.Apply = e.st })
	d, err := NewDriver(ex, st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Run(e.ctx); err == nil {
		t.Fatal("fixture did not stop")
	}
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	// Exactly the schema/data shape before 010: no job-plan table, all other
	// durable rows (including the full observed source plan and first apply) kept.
	for _, fixture := range []string{"tags_v36.sql", "areas_v34.sql", "cards_v30.sql", "evidence_reuse_v18.sql", "capture_sets_v11.sql"} {
		script, err := os.ReadFile(filepath.Join("..", "migrations", "testdata", fixture))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.raw.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.raw.Exec("DROP TABLE extraction_job_plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.raw.Exec("PRAGMA user_version=9"); err != nil {
		t.Fatal(err)
	}
	up, err := sqlite.Open(e.ctx, e.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = up.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := sqlite.OpenReadOnly(e.ctx, e.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	snap, err := ro.ReadJobSnapshot(e.ctx, pa, e.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := report.BuildReport(snap, report.ReportMeta{Command: "status", GeneratedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status == "ok" || len(rep.Holes) == 0 {
		t.Fatalf("v9 incomplete job became complete on upgrade: expected_windows=%d reported_windows=%d status=%s holes=%+v", len(e.cr.Windows), rep.Scope.Windows, rep.Status, rep.Holes)
	}
}
