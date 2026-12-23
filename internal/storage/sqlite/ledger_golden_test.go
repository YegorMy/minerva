package sqlite

import (
	"encoding/json"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestNativeLedgerDeltasAndPayloadGolden(t *testing.T) {
	j := newJFX(t)
	job := j.job(j.s, pa, "money-golden", metBudget(1000, 4))
	we := j.work(j.s, pa, job, 1)
	claim := j.mustClaim(j.s, pa, job, we, "attempt-golden", 60)
	j.expire(job.ID)
	if n, err := j.s.RecoverExpired(j.ctx, pa); err != nil || n != 1 {
		t.Fatalf("recover %d %v", n, err)
	}
	payload := []byte(`{"late":true}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("attempt-golden", payload, 25), payload, claim.Token); err != nil {
		t.Fatal(err)
	}
	cost := int64(30)
	req := model.ReconcileRequest{OperationID: "known-golden", LedgerID: "money-golden", AttemptID: "attempt-golden", ExpectedKind: "unknown", ExpectedSeq: 2, Decision: model.ReconcileKnownCost, MeteredPicoUSD: &cost, Evidence: "invoice", Reason: "confirmed"}
	if _, err := j.s.ReconcileLedger(j.ctx, owner, req); err != nil {
		t.Fatal(err)
	}
	rows, err := j.s.db.Query(`SELECT kind,d_calls,d_metered_pico,d_open_pico,d_unknown_pico,d_unknown_attempts,operation_id,decision FROM extraction_ledger ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]any
	for rows.Next() {
		var kind, op, decision string
		var calls, spent, open, unknown, attempts int64
		if err := rows.Scan(&kind, &calls, &spent, &open, &unknown, &attempts, &op, &decision); err != nil {
			t.Fatal(err)
		}
		got = append(got, []any{kind, calls, spent, open, unknown, attempts, op, decision})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	b, err := json.Marshal(got)
	const want = `[["reserve",0,0,60,0,0,"",""],["unknown",0,0,-60,60,1,"",""],["settle",0,25,0,0,0,"late",""],["reconcile",0,5,0,-60,-1,"known-golden","known_cost"]]`
	if err != nil || string(b) != want {
		t.Fatalf("ledger %s %v", b, err)
	}
	if got := j.str("SELECT payload_sha FROM extraction_ledger WHERE kind='reconcile'"); got != "d4f6e74376a00764b5b6a7c3d2c051da559243241b2bb11243277c12d08454c8" {
		t.Fatalf("reconcile payload sha %s", got)
	}
}
