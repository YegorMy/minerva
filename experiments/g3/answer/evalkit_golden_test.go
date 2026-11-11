package answer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/report"
)

// These synthetic bytes are captured on 8d5fdeb before moving any implementation.
func TestEvalkitFrozenAnswerBytes(t *testing.T) {
	f := newFx(t, fxOpts{full: true, nq: 2})
	plan := f.seal(t)
	backend := newFake(f.profile)
	opts := f.opts()
	opts.Concurrency = 1 // deterministic ledger order for the golden
	if _, err := answer.Run(context.Background(), f.dir, backend, opts); err != nil {
		t.Fatal(err)
	}
	ledgerBefore, err := os.ReadFile(f.in.Budget.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	planBytes, err := os.ReadFile(filepath.Join(f.dir, "PLAN.json"))
	if err != nil {
		t.Fatal(err)
	}
	selected, err := answer.Selected(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	status, err := answer.Status(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := report.LoadSnapshot(f.dir, report.StageInputs{})
	if err != nil {
		t.Fatal(err)
	}
	result := struct {
		Selected map[string]answer.SelectedAnswer
		Status   answer.RunReport
		Snapshot report.ExecutionSnapshot
	}{selected, status, snapshot}
	readBytes, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if plan.PlanID != snapshot.Plan.PlanID {
		t.Fatal("snapshot identity")
	}
	for name, got := range map[string][]byte{"evalkit-plan.json": planBytes, "evalkit-read.json": append(readBytes, '\n')} {
		want, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("frozen %s changed", name)
		}
	}
	ledgerAfter, err := os.ReadFile(f.in.Budget.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ledgerBefore, ledgerAfter) {
		t.Fatal("read-only APIs changed the aggregate ledger")
	}
	if backend.callCount() != len(plan.Tasks) {
		t.Fatal("read-only APIs called the backend")
	}
}
