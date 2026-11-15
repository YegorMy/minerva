package ownergists

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"aluna/minerva"
	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/model"
)

type batchReport struct {
	PlanID                                                     ident.SHA256
	Planned, Accepted, Written, Calls, Unassigned, ApplyErrors int
	States, ErrorCodes                                         map[string]int
	Money                                                      rundb.Exposure
	Shards                                                     []gistShard
}

func (p batchPlan) report(db *rundb.DB) (batchReport, error) {
	r := batchReport{PlanID: p.ID, Planned: p.Groups, States: map[string]int{}, ErrorCodes: map[string]int{}}
	err := db.WithTx(func(tx *sql.Tx) error {
		rows, e := tx.Query(`SELECT state,count(*) FROM task WHERE budget_scope=? GROUP BY state`, p.scope())
		if e != nil {
			return e
		}
		for rows.Next() {
			var state string
			var n int
			if e = rows.Scan(&state, &n); e != nil {
				rows.Close()
				return e
			}
			r.States[state] = n
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		rows, e = tx.Query(`SELECT a.error_code,count(*) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.error_code!='' GROUP BY a.error_code`, p.scope())
		if e != nil {
			return e
		}
		for rows.Next() {
			var code string
			var n int
			if e = rows.Scan(&code, &n); e != nil {
				rows.Close()
				return e
			}
			r.ErrorCodes[code] = n
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT count(*) FROM gist_applied`).Scan(&r.Written); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT count(*) FROM gist_group g LEFT JOIN gist_shard_group m ON m.group_ord=g.ord WHERE m.group_ord IS NULL`).Scan(&r.Unassigned); e != nil {
			return e
		}
		rows, e = tx.Query(`SELECT id,binding,input_sha,file_id,create_intent,remote_id,remote_json,collected FROM gist_shard ORDER BY id`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var s gistShard
			var raw string
			if e = rows.Scan(&s.ID, &s.Binding, &s.InputSHA, &s.FileID, &s.CreateIntent, &s.RemoteID, &raw, &s.Collected); e != nil {
				return e
			}
			if raw != "" && json.Unmarshal([]byte(raw), &s.Remote) != nil {
				return model.ErrConflict
			}
			r.Shards = append(r.Shards, s)
		}
		return rows.Err()
	})
	if err != nil {
		return r, err
	}
	r.Accepted = r.States[string(rundb.StateAccepted)]
	r.Money, err = db.Exposure(p.scope())
	if err != nil {
		return r, err
	}
	r.Calls, err = db.Calls(p.scope())
	return r, err
}

// applyBatch holds only one group and one saved response. Its progress lives in
// run.db, not an accumulated Nodes array. Remember and its native RequestID are
// the idempotency boundary if the process dies before recording the receipt.
func (p batchPlan) applyBatch(ctx context.Context, dir string) (batchReport, error) {
	db, err := openBatchDB(p, dir)
	if err != nil {
		return batchReport{}, err
	}
	defer db.Close()
	svc, err := minerva.Open(ctx, p.Data)
	if err != nil {
		return batchReport{}, err
	}
	defer svc.Close()
	var applyErr error
	failed := 0
	for ord := 1; ord <= p.Groups; ord++ {
		if err = ctx.Err(); err != nil {
			applyErr = err
			break
		}
		var state, output string
		var done bool
		err = db.WithTx(func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT t.state,COALESCE(a.output_json,''),EXISTS(SELECT 1 FROM gist_applied r WHERE r.group_ord=g.ord) FROM gist_group g JOIN task t ON t.task_id=g.id LEFT JOIN attempt a ON a.id=t.selected_attempt_id WHERE g.ord=?`, ord).Scan(&state, &output, &done)
		})
		if err != nil {
			applyErr = err
			break
		}
		if state != string(rundb.StateAccepted) || done {
			continue
		}
		g, _, e := loadGroup(db, ord)
		if e != nil {
			applyErr = e
			break
		}
		w, e := g.write([]byte(output))
		if e != nil {
			applyErr = e
			break
		}
		// Source spans and selected premises must still be current after Batch
		// latency. Unselected facts do not become extra canonical prerequisites.
		sources := g
		sources.Facts = nil
		e = (plan{Groups: []group{sources}}).verify(ctx, svc)
		if e == nil {
			for _, ref := range w.Premises {
				v, x := svc.OpenMemory(ctx, auth, ref)
				if x != nil || v.Belief == nil || v.Head != ref.Revision || v.Freshness != model.FreshnessCurrent {
					e = model.ErrConflict
					break
				}
			}
		}
		if e != nil {
			failed++
			applyErr = e
			continue
		}
		w.RequestID = p.scope() + ":" + g.ID
		receipt, e := svc.Remember(ctx, auth, w)
		if e != nil {
			failed++
			applyErr = e
			continue
		}
		n := node{Ref: receipt.Ref, GroupID: g.ID, Order: g.Order, Conversation: g.Conversation, Context: g.Context, SourceFrom: g.From, SourceTo: g.To, Windows: g.Works, Premises: w.Premises}
		for _, ev := range w.Evidence {
			n.Evidence = append(n.Evidence, *ev.Span)
		}
		raw, e := json.Marshal(n)
		if e != nil {
			applyErr = e
			break
		}
		err = db.WithTx(func(tx *sql.Tx) error {
			_, e := tx.Exec(`INSERT INTO gist_applied(group_ord,node_json) VALUES(?,?)`, ord, string(raw))
			return e
		})
		if err != nil {
			applyErr = err
			break
		}
	}
	r, err := p.report(db)
	if err != nil {
		return r, err
	}
	r.ApplyErrors = failed
	if err = replaceJSON(filepath.Join(dir, "REPORT.json"), r); err != nil {
		return r, err
	}
	if err = p.writeNodes(db, dir); err != nil {
		return r, err
	}
	return r, applyErr
}

func (p batchPlan) writeNodes(db *rundb.DB, dir string) error {
	f, err := os.CreateTemp(dir, ".nodes-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	for ord := 1; ord <= p.Groups; ord++ {
		var raw string
		err = db.WithTx(func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT node_json FROM gist_applied WHERE group_ord=?`, ord).Scan(&raw)
		})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err = f.WriteString(raw + "\n"); err != nil {
			return err
		}
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, "NODES.jsonl")); err != nil {
		return err
	}
	return artifact.SyncDir(dir)
}

// status reads metadata/money without a source writer or provider credentials.
func (p batchPlan) status(dir string) (batchReport, error) {
	db, err := rundb.OpenReadOnly(dir)
	if err != nil {
		return batchReport{}, err
	}
	defer db.Close()
	return p.report(db)
}
