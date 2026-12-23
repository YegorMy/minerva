package sqlite

// E06: migration 007 on a populated v6 store, untouched earlier migrations, and no text copy of
// a deleted source through any new table, getter, root, backup or export.

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
)

// downgradeToV6 turns a closed store into a populated v6 image: 007 only adds objects, so
// dropping them and resetting user_version is exact.
func downgradeToV6(t *testing.T, root string) {
	t.Helper()
	db := openRaw(t, root)
	defer db.Close()
	for _, tbl := range []string{"extraction_observe_seq", "extraction_time_binding", "extraction_captures", "extraction_window_sets", "extraction_mappings", "extraction_window_outcomes",
		"extraction_applies", "extraction_window_units", "extraction_owned", "extraction_window_install", "extraction_lineage", "extraction_job_plan"} { // 008, 009, 010
		if _, err := db.Exec("DROP TABLE IF EXISTS " + tbl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("ALTER TABLE extraction_jobs DROP COLUMN lease_term"); err != nil { // 008
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT name FROM pragma_table_info('extraction_progress')")
	if err != nil {
		t.Fatal(err)
	}
	var drop []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		if strings.HasPrefix(n, "last_probe_") || n == "status_seq" {
			drop = append(drop, n)
		}
	}
	rows.Close()
	for _, n := range drop {
		if _, err := db.Exec("ALTER TABLE extraction_progress DROP COLUMN " + n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(withoutEvidenceReuse(t) + "PRAGMA user_version=6"); err != nil {
		t.Fatal(err)
	}
}

func TestE06MigrationOnPopulatedV6(t *testing.T) {
	f := newSFX(t)
	// canonical receipt
	r1 := mustRemember(t, f.fx, bw("", 0, "r-old", model.StatusActive, span("a/n1", 0, 4)))
	// P2.1 jobs/attempts/ledger and an observation with a large seq
	cfg := stageConfig("", segBytes)
	rec := f.newJob(pa, "ledger-old", cfg)
	cr := f.cutWindows(pa, "a", "sc", segBytes)
	we := f.newWork(pa, rec, "sc", cr.Windows[0])
	if _, err := f.s.AdmitAndClaimFenced(f.ctx, pa, processingFence(t, f.s, rec.ID), model.AdmitRequest{WorkEpoch: we, AttemptID: "att-old", Fingerprint: "fp-1", Guard: guardFor(rec, we, "a/n1")}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RecordObserved(f.ctx, pa, cr.Obs.Manifest, 100); err != nil {
		t.Fatal(err)
	}
	lt0, err := f.s.LedgerTotals(f.ctx, pa, "ledger-old")
	if err != nil {
		t.Fatal(err)
	}
	counts := func() [5]int {
		return [5]int{f.count("SELECT count(*) FROM extraction_jobs"), f.count("SELECT count(*) FROM extraction_attempts"),
			f.count("SELECT count(*) FROM extraction_ledger"), f.count("SELECT count(*) FROM request_receipts"), f.count("SELECT count(*) FROM extraction_work")}
	}
	before := counts()
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s = nil
	downgradeToV6(t, f.root)
	for round := 0; round < 3; round++ { // upgrade, then plain reopens
		f.open()
		var v int
		if err := f.s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != migrations.Version {
			t.Fatalf("round %d: version %d (%v)", round, v, err)
		}
		if counts() != before {
			t.Fatalf("round %d: rows changed: %v -> %v", round, before, counts())
		}
		lt, err := f.s.LedgerTotals(f.ctx, pa, "ledger-old")
		if err != nil || lt != lt0 {
			t.Fatalf("round %d: ledger %+v -> %+v (%v)", round, lt0, lt, err)
		}
		r2 := mustRemember(t, f.fx, bw("", 0, "r-old", model.StatusActive, span("a/n1", 0, 4)))
		if !r2.Replayed || r2.Ref != r1.Ref {
			t.Fatalf("round %d: old canonical receipt: %+v vs %+v", round, r2, r1)
		}
		if att, err := f.s.LoadWork(f.ctx, pa, we.WorkKey); err != nil || len(att.Epochs) != 1 || len(att.Epochs[0].Attempts) != 1 {
			t.Fatalf("round %d: work detail %v", round, err)
		}
		for _, tbl := range []string{"extraction_observe_seq", "extraction_time_binding", "extraction_captures", "extraction_window_sets", "extraction_mappings", "extraction_window_outcomes"} {
			if f.count("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", tbl) != 1 {
				t.Fatalf("table %s missing", tbl)
			}
		}
		for _, col := range []string{"last_probe_sha", "last_probe_status", "last_probe_reason", "status_seq"} {
			if f.count("SELECT count(*) FROM pragma_table_info('extraction_progress') WHERE name=?", col) != 1 {
				t.Fatalf("column %s missing", col)
			}
		}
		p, err := f.s.Progress(f.ctx, pa, "a", "sc")
		if err != nil || p.ObservedSeq != 100 || f.count("SELECT status_seq FROM extraction_progress WHERE conversation_id='sc'") != 100 ||
			f.str("SELECT last_probe_sha FROM extraction_progress WHERE conversation_id='sc'") != "" {
			t.Fatalf("round %d: old progress row %+v %v", round, p, err)
		}
		// the floor: the first new observation is above every seq of v6
		o := f.observe(pa, "a", "sc2")
		if o.Seq != int64(101+round) {
			t.Fatalf("round %d: first seq after the migration %d", round, o.Seq)
		}
		// a v6 row without a stored probe is Changed, never silently unchanged
		if d := f.diff(pa, "a"); !sameSet(d.Changed, "sc") {
			t.Fatalf("round %d: %+v", round, d)
		}
		if err := f.s.Close(); err != nil {
			t.Fatal(err)
		}
		f.s = nil
	}
	f.open()
}

func TestE06MigrationsFiveAndSixAreUntouched(t *testing.T) {
	for file, want := range map[string]string{
		"005_beliefs.sql":         "8d2a13ca705dc6ceeffeaee124c6adf511440b32312f562a5736ce17f403c3a8",
		"006_extraction_jobs.sql": "190fb97d2245b844771dd37e0aaf01dce53a2d49662ec24eb6d01d11ea2811e2",
	} {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", file))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != want {
			t.Fatalf("%s was edited; a released migration is never rewritten", file)
		}
	}
	if migrations.Version < 7 || len(migrations.Ordered) != migrations.Version {
		t.Fatalf("version %d, %d migrations", migrations.Version, len(migrations.Ordered))
	}
	if _, err := os.Stat(filepath.Join("..", "..", "..", "migrations", "007_extraction_stage.sql")); err != nil {
		t.Fatal(err)
	}
}

func TestE06DeletedSourceLeavesNoTextCopy(t *testing.T) {
	f := newSFX(t)
	const marker = "E06-UNIQUE-MARKER-TEXT"
	f.importConv("a", "chatgpt", "o9", "sc9", "artS9", "a/q2", []model.Event{
		f.event("sc9", "a/q1", "", "user", "text", 1, &t1, `{}`, "first "+marker),
		f.event("sc9", "a/q2", "a/q1", "assistant", "text", 2, &t2, `{}`, "second reply")})
	cr := f.cutWindows(pa, "a", "sc9", segBytes)
	cfg := stageConfig(cr.M.TimeBindingSHA256, segBytes)
	rec := f.newJob(pa, "ledger-e06", cfg)
	we := f.newWork(pa, rec, "sc9", cr.Windows[0])
	req := f.capReq(pa, rec, we, cr, 0, "sc9")
	ref, err := f.s.CaptureWindow(f.ctx, pa, rec.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	// an unrelated work of another conversation, to prove roots are not interchangeable
	cr1 := f.cutWindows(pa, "a", "sc", segBytes)
	we1 := f.newWork(pa, rec, "sc", cr1.Windows[0])
	// before the deletion the text is readable through its own root only
	if b, err := f.s.ReadArtifact(f.ctx, pa, ref.InputSHA256, model.EpochRoot(we)); err != nil || !bytes.Contains(b, []byte(marker)) {
		t.Fatalf("own root: %v", err)
	}
	if _, err := f.s.ReadArtifact(f.ctx, pa, ref.InputSHA256, model.EpochRoot(we1)); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("another root: %v", err)
	}
	// revoke after capture: stored text is no longer released
	f.deny("a/q1")
	if _, err := f.s.LoadCapture(f.ctx, pa, we); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("revoked: %v", err)
	}
	f.allow()
	// a backup taken BEFORE the deletion is out of scope (external copy); everything after is checked
	f.materializeBlobs()
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "artS9"); err != nil {
		t.Fatal(err)
	}
	got, err := f.s.LoadCapture(f.ctx, pa, we)
	if !errors.Is(err, model.ErrDeleted) || got.Input != nil || got.Window.WireSHA256 != ref.InputSHA256 || got.Guard.SHA256() != ref.GuardSHA256 {
		t.Fatalf("LoadCapture after deletion: input=%v window=%s guard=%v err=%v", got.Input != nil, got.Window.WireSHA256, got.Guard.SHA256() == ref.GuardSHA256, err)
	}
	if _, err := f.s.ReadArtifact(f.ctx, pa, ref.InputSHA256, model.EpochRoot(we)); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("artifact after deletion: %v", err)
	}
	if _, err := f.s.ReadArtifact(f.ctx, pa, ref.InputSHA256, model.EpochRoot(we1)); err == nil {
		t.Fatal("another root reads a deleted body")
	}
	if _, err := f.s.ReadArtifact(f.ctx, pb, ref.InputSHA256, model.EpochRoot(we)); err == nil {
		t.Fatal("another principal reads a deleted body")
	}
	// metadata and getters: hash-only audit remains, no text
	if f.count("SELECT count(*) FROM extraction_captures WHERE wire_sha256=?", ref.InputSHA256) != 1 ||
		f.count("SELECT count(*) FROM extraction_artifacts WHERE kind='window_input' AND (body IS NOT NULL OR state<>'tombstoned')") != 0 {
		t.Fatal("capture hash or artifact tombstone state")
	}
	if chk, err := f.s.RecheckCapture(f.ctx, pa, we); err != nil || chk.Current {
		t.Fatalf("recheck of a deleted source: %+v %v", chk, err)
	}
	if dbFilesContain(t, f.root, marker) {
		t.Fatal("deleted text is still in the database files")
	}
	// a NEW backup and a restore of it, and a new export, carry no text either
	backup := filepath.Join(t.TempDir(), "backup")
	if err := f.s.Backup(f.ctx, owner, backup); err != nil {
		t.Fatal(err)
	}
	if fileContains(t, filepath.Join(backup, "minerva.db"), marker) {
		t.Fatal("the new backup carries deleted text")
	}
	restored := filepath.Join(t.TempDir(), "restored")
	if err := Restore(f.ctx, backup, restored, filepath.Join(f.root, "deletions.jsonl")); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(restored, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := Open(f.ctx, restored, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	if _, err := rs.ReadArtifact(f.ctx, pa, ref.InputSHA256, model.EpochRoot(we)); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("restored store: %v", err)
	}
	if lc, err := rs.LoadCapture(f.ctx, pa, we); !errors.Is(err, model.ErrDeleted) || lc.Input != nil {
		t.Fatalf("restored LoadCapture: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "export.jsonl")
	if err := f.s.Export(f.ctx, owner, "a", dst); err != nil {
		t.Fatal(err)
	}
	if fileContains(t, dst, marker) {
		t.Fatal("the new export carries deleted text")
	}
	_ = sql.ErrNoRows
}

// materializeBlobs gives every artifact row a real blob file with a matching digest, so that Backup
// (which verifies active blobs) works on the synthetic fixture.
func (f *sfx) materializeBlobs() {
	f.t.Helper()
	rows, err := f.s.db.QueryContext(f.ctx, "SELECT id,blob FROM artifacts WHERE deleted=0")
	if err != nil {
		f.t.Fatal(err)
	}
	type a struct{ id, ref string }
	var as []a
	for rows.Next() {
		var x a
		rows.Scan(&x.id, &x.ref)
		as = append(as, x)
	}
	rows.Close()
	for _, x := range as {
		content := []byte("blob of " + x.id)
		p := filepath.Join(f.root, "blobs", filepath.FromSlash(x.ref))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(p, content, 0o600); err != nil {
			f.t.Fatal(err)
		}
		sum := sha256.Sum256(content)
		f.exec("UPDATE artifacts SET digest=?,size=? WHERE id=?", hex.EncodeToString(sum[:]), len(content), x.id)
	}
}
