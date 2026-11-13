package ownerfunding

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aluna/minerva"
	"aluna/minerva/experiments/evalkit/rundb"
	_ "modernc.org/sqlite"
)

const usd = 1_000_000_000_000

type fixture struct {
	t         *testing.T
	dir, data string
	ledger    string
	attempts  int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	x := &fixture{t: t, dir: t.TempDir()}
	x.data = filepath.Join(x.dir, "store")
	x.ledger = filepath.Join(x.dir, "big-memory", "ledger.jsonl")
	if err := os.Mkdir(filepath.Dir(x.ledger), 0o700); err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.Open(context.Background(), x.data)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	return x
}

// spendIn books synthetic product-ledger rows (known spend and unknown reserve) in one ledger of the space.
func (x *fixture) spendIn(ledgerID, space string, settled, unknown int64) {
	x.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(x.data, "minerva.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		x.t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT OR IGNORE INTO extraction_ledgers(ledger_id,principal,space_id,mode,max_calls_per_work,price_table_id) VALUES(?,?,?,?,?,?)`,
		ledgerID, "local-owner", space, "metered", 1, "synthetic-prices"); err != nil {
		x.t.Fatal(err)
	}
	x.attempts++
	at := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err = db.Exec(`INSERT INTO extraction_ledger(ledger_id,job_id,attempt_id,kind,d_metered_pico,d_unknown_pico,d_unknown_attempts,at) VALUES(?,?,?,?,?,?,?,?)`,
		ledgerID, "job", fmt.Sprintf("attempt-%d", x.attempts), "settle", settled, unknown, boolInt(unknown > 0), at); err != nil {
		x.t.Fatal(err)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (x *fixture) run(phase, stage, runDir string, extra ...string) (map[string]any, error) {
	x.t.Helper()
	args := append([]string{"--phase", phase, "--data", x.data, "--space", "owner", "--stage", stage, "--ledger", x.ledger, "--run-dir", runDir}, extra...)
	var out bytes.Buffer
	err := execute(context.Background(), args, &out)
	var m map[string]any
	if err == nil {
		if e := json.Unmarshal(out.Bytes(), &m); e != nil {
			x.t.Fatalf("not JSON: %q", out.String())
		}
	}
	return m, err
}

func (x *fixture) lines(kind string) []map[string]any {
	x.t.Helper()
	b, err := os.ReadFile(x.ledger)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		x.t.Fatal(err)
	}
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if l != "" && json.Unmarshal([]byte(l), &m) == nil && m["kind"] == kind {
			out = append(out, m)
		}
	}
	return out
}

func (x *fixture) runDir(name string) string { return filepath.Join(x.dir, name) }

func TestAllocateIsIdempotentAndAnotherCapIsRefused(t *testing.T) {
	x := newFixture(t)
	first, err := x.run("allocate", "pilot", x.runDir("pilot"), "--cap-usd", "5")
	if err != nil || first["cap_usd"] != "5" || first["funding_remaining_usd"] != "95" {
		t.Fatalf("allocate: %v %v", first, err)
	}
	again, err := x.run("allocate", "pilot", x.runDir("pilot"), "--cap-usd", "5")
	if err != nil || again["allocation_id"] != first["allocation_id"] || len(x.lines("allocation")) != 1 {
		t.Fatalf("repeat is not a no-op: %v %v %d", again, err, len(x.lines("allocation")))
	}
	if _, err = x.run("allocate", "pilot", x.runDir("pilot"), "--cap-usd", "6"); err == nil || len(x.lines("allocation")) != 1 {
		t.Fatalf("another cap accepted: %v", err)
	}
	if n, err := rundb.CommittedPico(x.ledger); err != nil || n != 5*usd {
		t.Fatalf("committed %d %v", n, err)
	}
}

func TestAllocateRefusesWhatDoesNotFitUnderTheHundredDollars(t *testing.T) {
	x := newFixture(t)
	if _, err := x.run("allocate", "huge", x.runDir("huge"), "--cap-usd", "100.000000000001"); err == nil || len(x.lines("allocation")) != 0 {
		t.Fatalf("over $100 accepted: %v", err)
	}
	if _, err := x.run("allocate", "full", x.runDir("full"), "--cap-usd", "60"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.run("allocate", "gist", x.runDir("gist"), "--cap-usd", "40.000000000001"); err == nil || len(x.lines("allocation")) != 1 {
		t.Fatalf("over the remainder accepted: %v", err)
	}
	// The refusal left nothing bound: the same run directory takes a cap that fits.
	if m, err := x.run("allocate", "gist", x.runDir("gist"), "--cap-usd", "40"); err != nil || m["funding_remaining_usd"] != "0" {
		t.Fatalf("exact remainder refused: %v %v", m, err)
	}
}

func TestSettleWritesTheLedgerOnceAndRepeatIsNoop(t *testing.T) {
	x := newFixture(t)
	dir := x.runDir("pilot")
	if _, err := x.run("allocate", "pilot", dir, "--cap-usd", "5"); err != nil {
		t.Fatal(err)
	}
	x.spendIn("pilot-p2", "owner", 3*usd/2, usd/4) // $1.50 known + $0.25 unknown reserve
	first, err := x.run("settle", "pilot", dir)
	if err != nil {
		t.Fatal(err)
	}
	st := x.lines("settlement")
	if len(st) != 1 || st[0]["usd"] != "1.5" || st[0]["unknown_reserve_usd"] != "0.25" || st[0]["released_usd"] != "3.25" {
		t.Fatalf("settlement line: %v", st)
	}
	if info, err := os.Stat(filepath.Join(dir, "SETTLEMENT.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("SETTLEMENT.json: %v %v", info, err)
	}
	x.spendIn("pilot-p2", "owner", usd, 0) // later spend must not change a saved settlement
	second, err := x.run("settle", "pilot", dir)
	if err != nil || len(x.lines("settlement")) != 1 || fmt.Sprint(first) != fmt.Sprint(second) {
		t.Fatalf("repeat settle: %v %v %d", second, err, len(x.lines("settlement")))
	}
	if n, err := rundb.CommittedPico(x.ledger); err != nil || n != 7*usd/4 {
		t.Fatalf("committed %d %v", n, err)
	}
	if m, err := x.run("status", "pilot", dir); err != nil || m["settlement_saved"] != true || m["funding_remaining_usd"] != "98.25" {
		t.Fatalf("status: %v %v", m, err)
	}
}

func TestSettleChargesOnlyTheDeltaSinceThisStagesBaseline(t *testing.T) {
	x := newFixture(t)
	x.spendIn("earlier-stage", "owner", 2*usd, 0)   // another stage of the same space, before allocation
	x.spendIn("other-space", "elsewhere", 9*usd, 0) // other space: never counted
	dir := x.runDir("full")
	if _, err := x.run("allocate", "full", dir, "--cap-usd", "5"); err != nil {
		t.Fatal(err)
	}
	x.spendIn("full-p2", "owner", usd, usd/2)
	// A repeated allocate must keep the original baseline, not re-read the grown aggregate.
	if _, err := x.run("allocate", "full", dir, "--cap-usd", "5"); err != nil {
		t.Fatal(err)
	}
	if m, err := x.run("status", "full", dir); err != nil || fmt.Sprint(m["stage_spend_so_far"]) != fmt.Sprint(map[string]any{"settled_pico": float64(usd), "unknown_reserve_pico": float64(usd / 2), "open_reserve_pico": float64(0)}) {
		t.Fatalf("status delta: %v %v", m, err)
	}
	s, err := x.run("settle", "full", dir)
	if err != nil {
		t.Fatal(err)
	}
	st := x.lines("settlement")
	if len(st) != 1 || st[0]["usd"] != "1" || st[0]["unknown_reserve_usd"] != "0.5" || st[0]["released_usd"] != "3.5" || s["AllocationID"] == "" {
		t.Fatalf("attributed more than the delta: %v", st)
	}
}

func TestHelpIsSideEffectFreeAndBadInvocationsFail(t *testing.T) {
	x := newFixture(t)
	for _, help := range []string{"--help", "-h"} {
		dir := x.runDir("help" + help)
		var out bytes.Buffer
		if err := execute(context.Background(), []string{help, "--run-dir", dir}, &out); err != nil || !strings.Contains(out.String(), "--phase allocate") || !strings.Contains(out.String(), "--product-ledger") || !strings.Contains(out.String(), "Example:") {
			t.Fatalf("%s: %v", help, err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) || len(x.lines("allocation")) != 0 {
			t.Fatalf("%s created state", help)
		}
	}
	for name, args := range map[string][]string{
		"unknown flag":  {"--SECRET_FLAG"},
		"no flags":      {},
		"bad phase":     {"--phase", "pay", "--data", x.data, "--space", "owner", "--stage", "s", "--ledger", x.ledger, "--run-dir", x.runDir("p")},
		"missing cap":   {"--phase", "allocate", "--data", x.data, "--space", "owner", "--stage", "s", "--ledger", x.ledger, "--run-dir", x.runDir("p")},
		"relative path": {"--phase", "status", "--data", x.data, "--space", "owner", "--stage", "s", "--ledger", "ledger.jsonl", "--run-dir", x.runDir("p")},
		"extra arg":     {"--phase", "status", "stray"},
	} {
		var out bytes.Buffer
		if err := execute(context.Background(), args, &out); err == nil || strings.Contains(err.Error(), "SECRET_FLAG") || out.Len() != 0 {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
