package rundb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/money"
)

// QueuedAdmission binds the provider's opaque custom ID to a durable attempt.
// Attempts stay running for money accounting; their queued task is not recovered
// as a dead synchronous call while the provider still owns the request.
type QueuedAdmission struct {
	Admission
	TaskID, CustomID, RunnerFP string
	ReservePico                int64
}

const queueSchema = `
CREATE TABLE IF NOT EXISTS queued_batch(id TEXT PRIMARY KEY, binding TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS queued_batch_member(
 batch_id TEXT NOT NULL REFERENCES queued_batch(id), ordinal INTEGER NOT NULL,
 task_id TEXT NOT NULL REFERENCES task(task_id), attempt_id TEXT NOT NULL REFERENCES attempt(id),
 custom_id TEXT NOT NULL UNIQUE, runner_fp TEXT NOT NULL, reserve_pico INTEGER NOT NULL,
 PRIMARY KEY(batch_id,ordinal), UNIQUE(attempt_id));`

// QueueBatch atomically admits a complete, frozen set and binds it to key.
// Any refusal rolls back every reservation. Repeating the exact binding and
// ordered requests returns the original attempts, including after completion.
// The caller holds the process lease and persists provider create intent before
// any remote Create; no method here makes a network request.
func (d *DB) QueueBatch(key, binding string, requests []AdmitIn) ([]QueuedAdmission, error) {
	if key == "" || binding == "" || len(requests) == 0 || d.ro || d.lock == nil || !d.leased {
		return nil, ident.Fail(ident.CodeUsage, "queued batch")
	}
	var out []QueuedAdmission
	err := d.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(queueSchema); err != nil {
			return err
		}
		var have string
		err := tx.QueryRow(`SELECT binding FROM queued_batch WHERE id=?`, key).Scan(&have)
		if err == nil {
			if have != binding {
				return ident.Fail(ident.CodeIdentityDrift, "batch binding")
			}
			out, err = batchAdmissions(tx, key)
			if err != nil {
				return err
			}
			if len(out) != len(requests) {
				return ident.Fail(ident.CodeIdentityDrift, "batch size")
			}
			for i, r := range requests {
				if out[i].TaskID != r.TaskID || out[i].RunnerFP != r.RunnerFP || out[i].ReservePico != r.ReservePico {
					return ident.Fail(ident.CodeIdentityDrift, "batch request")
				}
			}
			return nil
		}
		if err != sql.ErrNoRows {
			return err
		}
		var budget admissionBudget
		if err := tx.QueryRow(`SELECT budget_scope FROM task WHERE task_id=?`, requests[0].TaskID).Scan(&budget.scope); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status!=?`, budget.scope, StatusCancelled).Scan(&budget.calls); err != nil {
			return err
		}
		budget.exposure, err = money.RunExposure(context.Background(), tx, budget.scope)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO queued_batch(id,binding) VALUES(?,?)`, key, binding); err != nil {
			return err
		}
		for i, r := range requests {
			if r.ReservePico < 0 {
				return ident.Fail(ident.CodeBudget, "negative reserve")
			}
			adm, blocked, err := d.admitTx(tx, r, &budget)
			if err != nil {
				return err
			}
			if blocked != nil {
				return blocked
			}
			h := sha256.Sum256([]byte("rundb-batch-custom/1\x00" + adm.AttemptID))
			item := QueuedAdmission{Admission: adm, TaskID: r.TaskID, CustomID: hex.EncodeToString(h[:]), RunnerFP: r.RunnerFP, ReservePico: r.ReservePico}
			if _, err := tx.Exec(`UPDATE task SET state=? WHERE task_id=?`, string(StateQueued), r.TaskID); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO queued_batch_member(batch_id,ordinal,task_id,attempt_id,custom_id,runner_fp,reserve_pico) VALUES(?,?,?,?,?,?,?)`, key, i, r.TaskID, adm.AttemptID, item.CustomID, r.RunnerFP, r.ReservePico); err != nil {
				return err
			}
			out = append(out, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func batchAdmissions(tx *sql.Tx, key string) ([]QueuedAdmission, error) {
	rows, err := tx.Query(`SELECT m.task_id,m.attempt_id,a.n,a.claim_seq,m.custom_id,m.runner_fp,m.reserve_pico FROM queued_batch_member m JOIN attempt a ON a.id=m.attempt_id WHERE m.batch_id=? ORDER BY m.ordinal`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueuedAdmission
	for rows.Next() {
		var a QueuedAdmission
		if err := rows.Scan(&a.TaskID, &a.AttemptID, &a.N, &a.ClaimSeq, &a.CustomID, &a.RunnerFP, &a.ReservePico); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
