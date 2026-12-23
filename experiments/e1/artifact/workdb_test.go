package artifact

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/money"
	"github.com/YegorMy/minerva/runner"
)

func workDB(t *testing.T, mode money.Billing, cap Money, calls int) (*WorkDB, string) {
	t.Helper()
	dir := t.TempDir()
	d, e := OpenWorkDB(dir, WorkBudget{Protocol: FinancialProtocol, RunID: "synthetic", Stage: "stage", PriceTable: "price", Billing: mode, Cap: cap, CallsCap: calls})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { d.Close() })
	return d, dir
}
func workExposure(t *testing.T, d *WorkDB) money.Exposure {
	t.Helper()
	e, err := money.RunExposure(context.Background(), d.db, "stage")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestWorkAndMoneyRollbackAndResultReplay(t *testing.T) {
	d, dir := workDB(t, money.BillingMetered, 100, 0)
	if e := d.Start("task", "a", 60, map[string]string{"type": "start", "id": "a"}); e != nil {
		t.Fatal(e)
	}
	if _, e := d.db.Exec("CREATE TRIGGER fail_reserve BEFORE INSERT ON ledger WHEN NEW.kind='reserve' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END"); e != nil {
		t.Fatal(e)
	}
	if e := d.Start("other", "b", 20, map[string]string{"type": "start", "id": "b"}); e == nil {
		t.Fatal("failed reserve left work")
	}
	var count int
	if e := d.db.QueryRow("SELECT count(*) FROM attempt").Scan(&count); e != nil || count != 1 {
		t.Fatalf("attempts=%d %v", count, e)
	}
	if _, e := d.db.Exec("DROP TRIGGER fail_reserve; CREATE TRIGGER fail_terminal BEFORE INSERT ON event WHEN NEW.kind='finish' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END"); e != nil {
		t.Fatal(e)
	}
	cost := Money(25)
	fin := map[string]string{"type": "finish", "id": "a"}
	c := WorkCost{Known: &cost}
	if e := d.Finish("a", fin, c); e == nil {
		t.Fatal("terminal failure committed money")
	}
	if ex := workExposure(t, d); ex != (money.Exposure{OpenReservePico: 60}) {
		t.Fatalf("rollback %+v", ex)
	}
	if _, e := d.db.Exec("DROP TRIGGER fail_terminal"); e != nil {
		t.Fatal(e)
	}
	if e := d.Finish("a", fin, c); e != nil {
		t.Fatal(e)
	}
	before, _, e := ReadWorkRows(dir, 1<<20)
	if e != nil {
		t.Fatal(e)
	}
	if e = d.Finish("a", fin, c); e != nil {
		t.Fatal("result replay", e)
	}
	changed := Money(30)
	if e = d.Finish("a", fin, WorkCost{Known: &changed}); e == nil {
		t.Fatal("same work rewrote its accounting")
	}
	after, _, e := ReadWorkRows(dir, 1<<20)
	if e != nil || string(before) != string(after) {
		t.Fatal("replay changed work", e)
	}
	if ex := workExposure(t, d); ex != (money.Exposure{SettledPico: 25}) {
		t.Fatalf("settled %+v", ex)
	}
}

func TestWorkLocalCapsUnknownSubscriptionAndBreach(t *testing.T) {
	t.Run("unknown holds across reopen", func(t *testing.T) {
		d, dir := workDB(t, money.BillingMetered, 100, 0)
		if e := d.Start("task", "a", 60, "start"); e != nil {
			t.Fatal(e)
		}
		if e := d.Finish("a", "unknown", WorkCost{}); e != nil {
			t.Fatal(e)
		}
		policy := d.budget
		d.Close()
		var e error
		d, e = OpenWorkDB(dir, policy)
		if e != nil {
			t.Fatal(e)
		}
		defer d.Close()
		if e = d.Start("other", "b", 41, "start"); !errors.Is(e, ErrCeiling) {
			t.Fatalf("unknown released: %v", e)
		}
		if ex := workExposure(t, d); ex != (money.Exposure{UnknownReservePico: 60}) {
			t.Fatalf("unknown %+v", ex)
		}
	})
	t.Run("subscription is not zero USD", func(t *testing.T) {
		d, _ := workDB(t, money.BillingSubscription, 0, 1)
		if e := d.Start("task", "a", 0, "start"); e != nil {
			t.Fatal(e)
		}
		in, out := int64(7), int64(3)
		eq := Money(99)
		if e := d.Finish("a", "done", WorkCost{Usage: runner.Usage{InputTokens: &in, OutputTokens: &out}, CLIEquivalent: &eq}); e != nil {
			t.Fatal(e)
		}
		var n int
		if e := d.db.QueryRow("SELECT count(*) FROM ledger WHERE delta_pico IS NOT NULL").Scan(&n); e != nil || n != 0 {
			t.Fatal("subscription recorded USD", e, n)
		}
		if e := d.Start("other", "b", 0, "start"); !errors.Is(e, ErrCallCap) {
			t.Fatalf("calls cap %v", e)
		}
	})
	t.Run("record breached bound and stop admission", func(t *testing.T) {
		d, _ := workDB(t, money.BillingMetered, 200, 0)
		if e := d.Start("task", "a", 100, "start"); e != nil {
			t.Fatal(e)
		}
		actual := Money(110)
		if e := d.Finish("a", "done", WorkCost{Known: &actual}); !errors.Is(e, ErrBoundBreach) {
			t.Fatalf("breach %v", e)
		}
		if ex := workExposure(t, d); ex.SettledPico != 110 {
			t.Fatalf("lost actual cost %+v", ex)
		}
		if e := d.Start("other", "b", 1, "start"); !errors.Is(e, ErrBoundBreach) {
			t.Fatalf("breach did not stop admission: %v", e)
		}
	})
}

func TestWorkRefusesLegacyJournalBeforeAnyWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalName)
	before := []byte("frozen legacy journal\n")
	if e := os.WriteFile(path, before, 0600); e != nil {
		t.Fatal(e)
	}
	_, e := OpenWorkDB(dir, WorkBudget{Protocol: FinancialProtocol, RunID: "r", Stage: "s", PriceTable: "p", Billing: money.BillingMetered, Cap: 100})
	if !errors.Is(e, ErrFinancialProtocol) {
		t.Fatalf("legacy accepted %v", e)
	}
	after, e := os.ReadFile(path)
	if e != nil || string(after) != string(before) {
		t.Fatal("archive changed")
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 1 {
		t.Fatal("archive gained files", entries, e)
	}
}

func TestWorkConcurrentAdmissionFitsLastCap(t *testing.T) {
	d, dir := workDB(t, money.BillingMetered, MustMoney("0.3"), 0)
	results := make(chan error, 5)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		go func() { results <- d.Start(id, id, MustMoney("0.1"), id) }()
	}
	admitted := 0
	for range 5 {
		e := <-results
		if e == nil {
			admitted++
		} else if !errors.Is(e, ErrCeiling) {
			t.Fatal(e)
		}
	}
	totals, e := ReadWorkTotals(dir)
	if e != nil || admitted != 3 || totals.Exposure.OpenReservePico != int64(MustMoney("0.3")) {
		t.Fatalf("admitted=%d totals=%+v %v", admitted, totals, e)
	}
	// A separate run gets its own explicit cap, with no shared funding balance.
	other, _ := workDB(t, money.BillingMetered, MustMoney("0.3"), 0)
	if e = other.Start("a", "a", MustMoney("0.3"), "start"); e != nil {
		t.Fatal(e)
	}
}

func TestWorkReadLiveWALAndClosedRunWithoutMutation(t *testing.T) {
	d, dir := workDB(t, money.BillingMetered, 100, 0)
	if e := d.Start("t", "a", 60, "started"); e != nil {
		t.Fatal(e)
	}
	// The header is already in the main file; the latest event lives in the WAL.
	rows, ok, e := ReadWorkRows(dir, 1<<20)
	if e != nil || !ok || string(rows) != "\"started\"\n" {
		t.Fatalf("live WAL %q %v %v", rows, ok, e)
	}
	if _, _, e = ReadWorkRows(dir, int64(len(rows))-1); !errors.Is(e, ErrTooLarge) {
		t.Fatalf("size gate %v", e)
	}
	if e = d.Close(); e != nil {
		t.Fatal(e)
	}
	before, _ := os.ReadDir(dir)
	main, _ := os.ReadFile(filepath.Join(dir, WorkDBName))
	afterRows, _, e := ReadWorkRows(dir, 1<<20)
	if e != nil || string(afterRows) != string(rows) {
		t.Fatalf("closed %q %v", afterRows, e)
	}
	after, _ := os.ReadDir(dir)
	afterMain, _ := os.ReadFile(filepath.Join(dir, WorkDBName))
	if len(before) != len(after) || string(main) != string(afterMain) {
		t.Fatal("read-only query changed closed run")
	}
}

func TestWorkRefusesOldDatabaseWithoutSideEffects(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, WorkDBName)
	if e := os.WriteFile(path, []byte("legacy financial database"), 0600); e != nil {
		t.Fatal(e)
	}
	before, _ := os.ReadFile(path)
	if e := CheckWorkDirectory(dir); !errors.Is(e, ErrFinancialProtocol) {
		t.Fatalf("preflight %v", e)
	}
	after, _ := os.ReadFile(path)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || string(before) != string(after) {
		t.Fatal("old database mutated")
	}
}
