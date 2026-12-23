package sqlite

// P2.4a C05 (read-only status): OpenReadOnly never writes, never migrates, never recovers
// and takes no data-directory lock. Real SQLite in t.TempDir(); synthetic data only.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
)

// dumpAll is a logical dump of every table (sorted rows) plus user_version.
func dumpAll(t *testing.T, root string) string {
	t.Helper()
	db := openRaw(t, root)
	defer db.Close()
	var b strings.Builder
	var uv int
	if err := db.QueryRow("PRAGMA user_version").Scan(&uv); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&b, "user_version=%d\n", uv)
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	for _, tb := range tables {
		if strings.Contains(tb, "fts") && strings.Contains(tb, "_") && (strings.HasSuffix(tb, "_data") || strings.HasSuffix(tb, "_idx") || strings.HasSuffix(tb, "_docsize") || strings.HasSuffix(tb, "_config")) {
			continue // shadow tables of virtual tables are covered by the main file hash below
		}
		r, err := db.Query("SELECT * FROM \"" + tb + "\"")
		if err != nil {
			continue // virtual-table modules that need an extension: covered by the file hash
		}
		cols, _ := r.Columns()
		var lines []string
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, fmt.Sprint(vals...))
		}
		r.Close()
		sort.Strings(lines)
		fmt.Fprintf(&b, "== %s %d\n%s\n", tb, len(lines), strings.Join(lines, "\n"))
	}
	return b.String()
}

func dirNames(t *testing.T, root string) string {
	t.Helper()
	es, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, e := range es {
		n = append(n, e.Name())
	}
	return strings.Join(n, ",")
}

func fileBytes(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStatusOpenLeavesExpiredLeaseAndLedgerByteIdentical(t *testing.T) {
	j := newJFX(t)
	rec := j.job(j.s, pa, "L-ro", metBudget(10_000, 4))
	we := j.work(j.s, pa, rec, 1)
	j.mustClaim(j.s, pa, rec, we, "a1", 55)
	j.expire(rec.ID) // an expired lease with a dangling intent: a write-Open would turn it into unknown
	if err := j.s.Close(); err != nil {
		t.Fatal(err)
	}
	j.s = nil
	root := j.root
	before, names := dumpAll(t, root), dirNames(t, root)
	dbBefore := fileBytes(t, filepath.Join(root, "minerva.db"))
	if !strings.Contains(before, "intent") {
		t.Fatalf("fixture: the dangling intent is missing:\n%.2000s", before)
	}

	ro, err := OpenReadOnly(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ro.SchemaVersion() != migrations.Version {
		t.Fatalf("schema version %d", ro.SchemaVersion())
	}
	var status string
	if err := ro.ReadTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT status FROM extraction_attempts WHERE id='a1'").Scan(&status)
	}); err != nil || status != "intent" {
		t.Fatalf("status read: %q %v", status, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	if after := dumpAll(t, root); after != before {
		t.Fatalf("read-only status changed the database:\n--- before\n%.1500s\n--- after\n%.1500s", before, after)
	}
	if !bytes.Equal(fileBytes(t, filepath.Join(root, "minerva.db")), dbBefore) {
		t.Fatal("main database file bytes changed")
	}
	if got := dirNames(t, root); got != names {
		t.Fatalf("data directory entries changed: %q -> %q", names, got)
	}
}

func TestReadOnlyTakesNoLockAndSeesOneSnapshot(t *testing.T) {
	j := newJFX(t) // j.s holds the exclusive data-directory flock
	rec := j.job(j.s, pa, "L-snap", metBudget(10_000, 4))
	ro, err := OpenReadOnly(context.Background(), j.root, nil)
	if err != nil {
		t.Fatalf("a live writer must not block status: %v", err)
	}
	defer ro.Close()
	count := func(tx *sql.Tx) (n int) {
		if err := tx.QueryRow("SELECT count(*) FROM extraction_jobs").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	err = ro.ReadTx(context.Background(), func(tx *sql.Tx) error {
		first := count(tx)
		if first != 1 {
			t.Fatalf("jobs %d", first)
		}
		if _, err := j.s.CreateJob(j.ctx, pa, jspec(pa, "L-snap2", metBudget(10_000, 4))); err != nil { // a writer commits mid-read
			t.Fatal(err)
		}
		if again := count(tx); again != first {
			t.Fatalf("the read tx must be one snapshot: %d then %d", first, again)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = rec
	ro.ReadTx(context.Background(), func(tx *sql.Tx) error { // a later snapshot sees the commit
		if n := count(tx); n != 2 {
			t.Fatalf("later snapshot: %d", n)
		}
		return nil
	})
}

func TestReadOnlyHandleCannotWrite(t *testing.T) {
	j := newJFX(t)
	j.s.Close()
	j.s = nil
	ro, err := OpenReadOnly(context.Background(), j.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	err = ro.ReadTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE extraction_jobs SET state='x'")
		if err == nil {
			_, err = tx.Exec("CREATE TABLE zz(a)")
		}
		return err
	})
	if err == nil {
		t.Fatal("a read-only handle accepted a write")
	}
}

func TestOldSchemaVersionIsRefusedAndTheFileIsUntouched(t *testing.T) {
	for name, version := range map[string]int{"older": migrations.Version - 1, "newer": migrations.Version + 1} {
		t.Run(name, func(t *testing.T) {
			j := newJFX(t)
			j.s.Close()
			j.s = nil
			db := openRaw(t, j.root)
			if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
				t.Fatal(err)
			}
			db.Close()
			before, names := dumpAll(t, j.root), dirNames(t, j.root)
			dbBefore := fileBytes(t, filepath.Join(j.root, "minerva.db"))

			ro, err := OpenReadOnly(context.Background(), j.root, nil)
			if err == nil {
				ro.Close()
				t.Fatal("a schema version other than the current one must be refused")
			}
			if !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("want ErrInvalid (exit 2), got %v", err)
			}
			if name == "older" && !strings.Contains(err.Error(), "minerva extract resume") {
				t.Fatalf("the refusal must name the write command that migrates: %v", err)
			}
			if dumpAll(t, j.root) != before || !bytes.Equal(fileBytes(t, filepath.Join(j.root, "minerva.db")), dbBefore) || dirNames(t, j.root) != names {
				t.Fatal("the refused open changed the store")
			}
		})
	}
}

func TestOpenReadOnlyNeverCreatesAnything(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	if ro, err := OpenReadOnly(context.Background(), missing, nil); err == nil {
		ro.Close()
		t.Fatal("missing data directory accepted")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("OpenReadOnly created the data directory: %v", err)
	}
	empty := t.TempDir()
	if ro, err := OpenReadOnly(context.Background(), empty, nil); err == nil {
		ro.Close()
		t.Fatal("a directory without a database accepted")
	}
	if es, _ := os.ReadDir(empty); len(es) != 0 {
		t.Fatalf("OpenReadOnly created files: %v", es)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	if ro, err := OpenReadOnly(context.Background(), link, nil); err == nil {
		ro.Close()
		t.Fatal("symlinked data directory accepted")
	}
}
