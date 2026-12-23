// Package worktest edits synthetic E1 work databases for reader and recovery tests.
// Production commands do not import it.
package worktest

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"path/filepath"
	"testing"
)

func DB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	d, e := sql.Open("sqlite", "file:"+filepath.Join(dir, artifact.WorkDBName)+"?mode=rw&_pragma=busy_timeout(10000)")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { d.Close() })
	return d
}
func Open(t *testing.T, dir string) *artifact.WorkDB {
	t.Helper()
	d := DB(t, dir)
	var raw []byte
	if e := d.QueryRow("SELECT identity_json FROM policy").Scan(&raw); e != nil {
		t.Fatal(e)
	}
	var b artifact.WorkBudget
	if e := json.Unmarshal(raw, &b); e != nil {
		t.Fatal(e)
	}
	w, e := artifact.OpenWorkDB(dir, b)
	if e != nil {
		t.Fatal(e)
	}
	return w
}
func Rows(t *testing.T, dir string) []byte {
	t.Helper()
	b, ok, e := artifact.ReadWorkRows(dir, 1<<30)
	if e != nil || !ok {
		t.Fatalf("work rows: present=%v %v", ok, e)
	}
	return b
}
func Rewrite(t *testing.T, dir string, raw []byte) {
	t.Helper()
	d := DB(t, dir)
	tx, e := d.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	var n int
	if e = tx.QueryRow("SELECT count(*) FROM event").Scan(&n); e != nil {
		t.Fatal(e)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != n {
		t.Fatalf("rewrite changes event count: %d -> %d", n, len(lines))
	}
	for i, line := range lines {
		if _, e = tx.Exec("UPDATE event SET body=? WHERE seq=?", append(line, '\n'), i+1); e != nil {
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
}
func Exec(t *testing.T, dir, q string, args ...any) {
	t.Helper()
	if _, e := DB(t, dir).Exec(q, args...); e != nil {
		t.Fatal(e)
	}
}
