package rundb_test

import (
	"encoding/json"
	"os"
	"testing"

	"aluna/minerva/experiments/evalkit/rundb"
)

func TestSolCAllocationRowMustMatchTheRecordedCapAndBinding(t *testing.T) {
	for _, field := range []string{"cap_usd", "parent_plan_id", "run_db_id", "stage"} {
		t.Run(field, func(t *testing.T) {
			f := anthFunding(t)
			d, _ := openJob(t, t.TempDir(), anthSpec("jobA", 50, 705, f), 3)
			if _, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-ta", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(f.LedgerPath)
			if err != nil {
				t.Fatal(err)
			}
			var line map[string]any
			if err := json.Unmarshal(raw, &line); err != nil {
				t.Fatal(err)
			}
			line[field] = "different"
			if field == "cap_usd" {
				line[field] = "0"
			}
			raw, err = json.Marshal(line)
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, '\n')
			if field == "cap_usd" {
				raw = append(raw, []byte("{\"stage\":\"other-consumer\",\"usd\":\"99\",\"unknown_reserve_usd\":\"0\",\"open_reserve_usd\":\"0\"}\n")...)
			}
			if err := os.WriteFile(f.LedgerPath, raw, 0600); err != nil {
				t.Fatal(err)
			}
			_, err = d.Admit(rundb.AdmitIn{TaskID: "jobA-tb", RunnerFP: "fp", ReservePico: usd1, Now: t0})
			if err == nil {
				ex, _ := d.Exposure("jobA")
				t.Fatalf("changed %s accepted under the old allocation ID; exposure=%+v (cap case: 99 USD elsewhere + 2 USD open exceeds 100)", field, ex)
			}
		})
	}
}
