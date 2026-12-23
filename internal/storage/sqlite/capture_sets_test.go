package sqlite

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// Reuse the existing E05 source fixture: two identical sets and one valid
// display-ordinal variant, all with the same semantic window-set digest.
func capturedSets(t *testing.T) (*sfx, model.JobRecord, []model.WindowCapture) {
	t.Helper()
	f := newSFX(t)
	c := f.captureSetup(0)
	ctx := storage.WithSourceReuse(f.ctx)
	var reqs []model.WindowCapture
	for i := 0; i < 3; i++ {
		we := f.newWork(pa, c.rec, "sc", c.cr.Windows[i])
		req := f.capReq(pa, c.rec, we, c.cr, i, "sc")
		if i == 2 {
			req.WindowSet = copyWindows(req.WindowSet)
			for j := range req.WindowSet {
				req.WindowSet[j].Ordinal += 10
			}
			req.Window = req.WindowSet[i]
		}
		if _, err := f.s.CaptureWindow(ctx, pa, c.rec.ID, req); err != nil {
			t.Fatal(err)
		}
		reqs = append(reqs, req)
	}
	return f, c.rec, reqs
}

func TestCaptureSetsShareExactBytesAndPreserveDisplayVariants(t *testing.T) {
	f, rec, reqs := capturedSets(t)
	if f.count("SELECT count(*) FROM extraction_captures") != 3 || f.count("SELECT count(*) FROM extraction_window_sets") != 2 || f.count("SELECT count(DISTINCT window_set_digest) FROM extraction_captures") != 1 {
		t.Fatal("exact sharing lost a set or a valid metadata variant")
	}
	ctx := storage.WithSourceReuse(f.ctx)
	for _, req := range reqs {
		b, err := json.Marshal(req.WindowSet)
		if err != nil {
			t.Fatal(err)
		}
		raw := f.str(`SELECT s.window_set_json FROM extraction_captures c
 JOIN extraction_window_sets s ON s.sha256=c.window_set_sha256 WHERE c.work_key=?`, req.WorkKey)
		if raw != string(b) {
			t.Fatal("set JSON bytes changed")
		}
		ref, err := f.s.CaptureWindow(ctx, pa, rec.ID, req)
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
		got, err := f.s.LoadCapture(ctx, pa, req.WorkEpoch)
		if err != nil || jsonOf(got.WindowSet) != jsonOf(req.WindowSet) || got.Guard.SHA256() != ref.GuardSHA256 {
			t.Fatalf("roundtrip: %v", err)
		}
		// Mutating nested slices and time pointers cannot poison another load.
		got.WindowSet[0].Ordinal = -1
		got.WindowSet[0].Slices[0].Alias = "changed"
		if at := got.WindowSet[0].Slices[0].OccurredAt; at != nil {
			*at = time.Now().UTC()
		}
		again, err := f.s.LoadCapture(ctx, pa, req.WorkEpoch)
		if err != nil || jsonOf(again.WindowSet) != jsonOf(req.WindowSet) {
			t.Fatalf("caller changed cached set: %v", err)
		}
	}
	if _, err := f.s.LoadCapture(ctx, pb, reqs[0].WorkEpoch); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("cache bypassed ownership: %v", err)
	}
	if _, err := f.s.LoadCapture(ctx, pa, reqs[0].WorkEpoch); err != nil {
		t.Fatal(err)
	}
	f.deny(reqs[0].Window.Slices[0].EventID)
	if _, err := f.s.LoadCapture(ctx, pa, reqs[0].WorkEpoch); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("cache bypassed source revocation: %v", err)
	}
	f.allow()
	f.materializeBlobs()
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "artS"); err != nil {
		t.Fatal(err)
	}
	got, err := f.s.LoadCapture(ctx, pa, reqs[0].WorkEpoch)
	if !errors.Is(err, model.ErrDeleted) || got.Input != nil || jsonOf(got.WindowSet) != jsonOf(reqs[0].WindowSet) {
		t.Fatalf("cached deletion lost metadata or released text: %v", err)
	}
}

// Only test databases are converted back to the released layout to exercise
// the real Open migration. This is not a production downgrade path.
func captureSetsV11SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "testdata", "capture_sets_v11.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return withoutEvidenceReuse(t) + string(b)
}

func captureSetsV11(t *testing.T, f *sfx) {
	t.Helper()
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s = nil
	db := openRaw(t, f.root)
	defer db.Close()
	_, err := db.Exec(captureSetsV11SQL(t))
	if err != nil {
		t.Fatal(err)
	}
}

func TestCaptureSetsMigrationPreservesCapturesAndUnknownMoney(t *testing.T) {
	f, rec, reqs := capturedSets(t)
	var before []string
	for _, req := range reqs {
		cp, err := f.s.LoadCapture(f.ctx, pa, req.WorkEpoch)
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, jsonOf(cp))
	}
	cp, err := f.s.LoadCapture(f.ctx, pa, reqs[0].WorkEpoch)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := f.s.AdmitAndClaimFenced(f.ctx, pa, processingFence(t, f.s, rec.ID), model.AdmitRequest{WorkEpoch: cp.WorkEpoch, Guard: cp.Guard, AttemptID: "set-migration-unknown", Fingerprint: "synthetic", ReservePicoUSD: 40})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.FinishAttempt(f.ctx, pa, model.AttemptResult{AttemptID: claim.Attempt.ID, Status: "unknown"}, claim.Token); err != nil {
		t.Fatal(err)
	}
	money, err := f.s.LedgerTotals(f.ctx, pa, rec.LedgerID)
	if err != nil || money.UnknownAttempts != 1 {
		t.Fatalf("unknown fixture: %+v %v", money, err)
	}
	ledgerRows := f.count("SELECT count(*) FROM extraction_ledger")
	captureSetsV11(t, f)
	// Noncanonical JSON must also survive byte for byte; no reserialization.
	db := openRaw(t, f.root)
	if _, err := db.Exec("UPDATE extraction_captures SET window_set_json=char(10)||window_set_json||char(10) WHERE work_key=?", reqs[2].WorkKey); err != nil {
		t.Fatal(err)
	}
	var exact string
	if err := db.QueryRow("SELECT window_set_json FROM extraction_captures WHERE work_key=?", reqs[2].WorkKey).Scan(&exact); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for round := 0; round < 2; round++ {
		f.open()
		if f.count("PRAGMA user_version") != migrations.Version || f.count("SELECT count(*) FROM extraction_window_sets") != 2 {
			t.Fatal("migration/reopen layout")
		}
		for i, req := range reqs {
			got, err := f.s.LoadCapture(f.ctx, pa, req.WorkEpoch)
			if err != nil || jsonOf(got) != before[i] {
				t.Fatalf("capture %d changed in round %d: %v", i, round, err)
			}
		}
		if got := f.str(`SELECT s.window_set_json FROM extraction_captures c JOIN extraction_window_sets s
 ON s.sha256=c.window_set_sha256 WHERE c.work_key=?`, reqs[2].WorkKey); got != exact {
			t.Fatal("migration changed exact JSON bytes")
		}
		after, err := f.s.LedgerTotals(f.ctx, pa, rec.LedgerID)
		if err != nil || after != money || f.count("SELECT count(*) FROM extraction_ledger") != ledgerRows {
			t.Fatal("migration changed money")
		}
		if _, err := f.s.CaptureWindow(f.ctx, pa, rec.ID, reqs[0]); err != nil {
			t.Fatalf("migrated replay: %v", err)
		}
		if round == 0 {
			if err := f.s.Close(); err != nil {
				t.Fatal(err)
			}
			f.s = nil
		}
	}
}

func TestCaptureSetsMigrationFailureRollsBackToV11(t *testing.T) {
	f, _, reqs := capturedSets(t)
	captureSetsV11(t, f)
	db := openRaw(t, f.root)
	defer db.Close()
	tx, err := db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(migrations.Ordered[11]); err != nil {
		t.Fatal(err)
	}
	// A skipped insert must also abort migration, before the old table is dropped.
	if _, err := tx.Exec(`CREATE TRIGGER skip_capture_transfer BEFORE INSERT ON extraction_captures_v12
 BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	if err := transferCaptureSets(f.ctx, tx); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("expected skipped-row conflict, got %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var version, count int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 11 {
		t.Fatalf("rollback version %d: %v", version, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM extraction_captures WHERE window_set_json<>''").Scan(&count); err != nil || count != len(reqs) {
		t.Fatalf("rollback rows %d: %v", count, err)
	}
	db.Close()
	f.open() // a normal retry now succeeds
}
