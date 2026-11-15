package rundb

import (
	"strings"
	"testing"
)

func TestQueryIndexesServeHotScansAndKeepResults(t *testing.T) {
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`INSERT INTO run(id,kind,plan_sha,identity_json,instance_id) VALUES('s','answer','p','{}','i')`,
		`INSERT INTO task(task_id,kind,budget_scope,qid_opaque,request_sha,state) VALUES('t1','answer','s','q','r','unrun'),('t2','answer','s','q','r','unrun')`,
		`INSERT INTO attempt(id,task_id,n,claim_seq,runner_fingerprint,status,reserve_pico) VALUES
		 ('a1','t1',1,1,'f','accepted',100),('a2','t1',2,2,'f','unknown',200),('a3','t2',1,1,'f','running',300),('a4','t2',2,2,'f','cancelled',0)`,
		`INSERT INTO ledger(stage,attempt_id,kind,billing,delta_pico,at) VALUES
		 ('s','a1','settle','metered',70,'x'),('s','a2','unknown','metered',NULL,'x'),('s','a1','adjust','metered',-5,'x')`,
	} {
		if _, err := d.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	before, err := d.Exposure("s")
	if err != nil {
		t.Fatal(err)
	}
	calls, err := d.Calls("s")
	if err != nil {
		t.Fatal(err)
	}

	plan := func(q string) string {
		rows, err := d.db.Query("EXPLAIN QUERY PLAN "+q, "s", "cancelled")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			out = append(out, detail)
		}
		return strings.Join(out, "\n")
	}
	for _, c := range []struct{ q, idx string }{
		{`SELECT SUM(delta_pico) FROM ledger WHERE stage=? AND billing='metered'`, "ledger_stage"},
		{`SELECT SUM(a.reserve_pico) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status!='running'`, "task_budget_scope"},
		{`SELECT COUNT(*) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=?`, "task_budget_scope"},
		{`SELECT a.id FROM attempt a WHERE a.status='running' AND ?=?`, "attempt_status"},
	} {
		if p := plan(c.q); !strings.Contains(p, "USING INDEX "+c.idx) && !strings.Contains(p, "USING COVERING INDEX "+c.idx) {
			t.Errorf("%s not used:\n%s", c.idx, p)
		}
	}

	// Same results without the indexes.
	if _, err := d.db.Exec(`DROP INDEX task_budget_scope; DROP INDEX ledger_stage; DROP INDEX attempt_status`); err != nil {
		t.Fatal(err)
	}
	after, _ := d.Exposure("s")
	callsAfter, _ := d.Calls("s")
	if after != before || callsAfter != calls {
		t.Fatalf("results changed: %+v/%d vs %+v/%d", before, calls, after, callsAfter)
	}
	// Reopening an existing DB without the indexes restores them.
	dir := d.dir
	d.Close()
	d2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	var n int
	if err := d2.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN('task_budget_scope','ledger_stage','attempt_status')`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("indexes after reopen: %d %v", n, err)
	}
}
