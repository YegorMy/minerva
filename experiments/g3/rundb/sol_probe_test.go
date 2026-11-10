package rundb_test

import (
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/rundb"
	"os"
	"path/filepath"
	"testing"
)

func TestSolMalformedAggregateRefused(t *testing.T) {
	for _, raw := range []string{`{"kind":42,"usd":"0"}`, `{"kind":"allocation","allocation_id":"other","budget_scope":"other","stage":"answer"}`, `{"usd":"40","usd":"0"}`} {
		path := filepath.Join(t.TempDir(), "ledger.jsonl")
		os.WriteFile(path, []byte(raw+"\n"), 0600)
		a := rundb.Allocation{Scope: "new", Stage: "answer", CapPico: 40_000_000_000_000, CallsCap: 1, Binding: rundb.ExecBinding{CanonicalRoot: "/synthetic", RunDBID: "db", InstanceID: "instance", ParentPlanID: h("p")}}
		_, err := rundb.SealAllocation(path, a, 40_000_000_000_000, t0)
		if ident.CodeOf(err) != ident.CodeLedgerSchema {
			t.Errorf("malformed aggregate accepted: %s err=%v", raw, err)
		}
	}
}
