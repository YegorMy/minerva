package armdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
)

const schema = `
CREATE TABLE IF NOT EXISTS arm_parent(
  task TEXT PRIMARY KEY, scope TEXT NOT NULL, qid TEXT NOT NULL, state_json TEXT NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS arm_obs(
  task TEXT NOT NULL REFERENCES arm_parent(task), step INTEGER NOT NULL, obs_json TEXT NOT NULL,
  PRIMARY KEY(task, step));
CREATE TABLE IF NOT EXISTS arm_handle(
  task TEXT NOT NULL REFERENCES arm_parent(task), step INTEGER NOT NULL, ord INTEGER NOT NULL, target_json TEXT NOT NULL,
  PRIMARY KEY(task, step, ord));
CREATE TABLE IF NOT EXISTS arm_final(
  task TEXT PRIMARY KEY REFERENCES arm_parent(task), outcome TEXT NOT NULL, envelope BLOB, envelope_sha TEXT NOT NULL,
  source_child_task TEXT NOT NULL, source_attempt TEXT NOT NULL);
`

// state is everything the journal keeps about one parent, as one JSON value in arm_parent.
// Committed tool results and their handles live in arm_obs and arm_handle; a committed
// model decision is kept here with its payload.
type state struct {
	Config   *arm.ConfigBinding
	Steps    []step
	Terminal arm.TerminalOutcome
}

type step struct {
	ID        arm.StepIdentity
	Failed    int
	Committed bool
	Model     *arm.ModelObservation
	Usage     json.RawMessage
}

func key(t arm.TaskKey) string {
	b, _ := json.Marshal(t)
	return string(b)
}

func load(tx *sql.Tx, task arm.TaskKey) (state, error) {
	var raw string
	var s state
	err := tx.QueryRow(`SELECT state_json FROM arm_parent WHERE task=?`, key(task)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return s, fmt.Errorf("armdb: parent %+v is not sealed", task)
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal([]byte(raw), &s)
}

func save(tx *sql.Tx, task arm.TaskKey, s state) error {
	raw, _ := json.Marshal(s)
	_, err := tx.Exec(`UPDATE arm_parent SET state_json=? WHERE task=?`, string(raw), key(task))
	return err
}

// update loads the parent state, lets fn change it and stores it, in one transaction.
func (b *Bridge) update(task arm.TaskKey, fn func(tx *sql.Tx, s *state) error) error {
	return b.db.WithTx(func(tx *sql.Tx) error {
		s, err := load(tx, task)
		if err != nil {
			return err
		}
		if err := fn(tx, &s); err != nil {
			return err
		}
		return save(tx, task, s)
	})
}

// record builds the journal record of a step; a committed tool step reads its
// observation and delivered targets from arm_obs and arm_handle.
func record(tx *sql.Tx, task arm.TaskKey, st step) (arm.StepRecord, error) {
	rec := arm.StepRecord{Identity: st.ID, Failed: st.Failed, Committed: st.Committed, Model: st.Model, Usage: st.Usage}
	if !st.Committed || st.ID.Kind != arm.StepTool {
		return rec, nil
	}
	var obs string
	if err := tx.QueryRow(`SELECT obs_json FROM arm_obs WHERE task=? AND step=?`, key(task), st.ID.Index).Scan(&obs); err != nil {
		return rec, err
	}
	rec.Tool = &arm.ToolObservation{}
	if err := json.Unmarshal([]byte(obs), rec.Tool); err != nil {
		return rec, err
	}
	rows, err := tx.Query(`SELECT target_json FROM arm_handle WHERE task=? AND step=? ORDER BY ord`, key(task), st.ID.Index)
	if err != nil {
		return rec, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var t arm.HandleTarget
		if err := rows.Scan(&raw); err != nil {
			return rec, err
		}
		if err := json.Unmarshal([]byte(raw), &t); err != nil {
			return rec, err
		}
		rec.Targets = append(rec.Targets, t)
	}
	return rec, rows.Err()
}

// ---- arm.StepJournal ----

func (b *Bridge) Load(_ context.Context, task arm.TaskKey) (arm.JournalState, error) {
	var js arm.JournalState
	err := b.db.WithTx(func(tx *sql.Tx) error {
		s, err := load(tx, task)
		if err != nil {
			return err
		}
		js = arm.JournalState{Config: s.Config, Terminal: s.Terminal}
		for _, st := range s.Steps {
			rec, err := record(tx, task, st)
			if err != nil {
				return err
			}
			js.Steps = append(js.Steps, rec)
		}
		return nil
	})
	return js, err
}

func (b *Bridge) BindConfig(_ context.Context, task arm.TaskKey, c arm.ConfigBinding) error {
	return b.update(task, func(_ *sql.Tx, s *state) error {
		switch {
		case s.Config == nil:
			s.Config = &c
		case *s.Config != c:
			return arm.ErrDrift
		}
		return nil
	})
}

func (b *Bridge) Register(_ context.Context, task arm.TaskKey, id arm.StepIdentity) (arm.StepRecord, error) {
	var rec arm.StepRecord
	err := b.update(task, func(tx *sql.Tx, s *state) error {
		switch {
		case id.Index < len(s.Steps):
			if s.Steps[id.Index].ID != id {
				return arm.ErrDrift
			}
		case id.Index == len(s.Steps):
			s.Steps = append(s.Steps, step{ID: id})
		default:
			return fmt.Errorf("armdb: step %d registered out of order", id.Index)
		}
		var err error
		rec, err = record(tx, task, s.Steps[id.Index])
		return err
	})
	return rec, err
}

func (b *Bridge) RecordFailure(_ context.Context, task arm.TaskKey, index int) error {
	return b.update(task, func(_ *sql.Tx, s *state) error {
		s.Steps[index].Failed++
		return nil
	})
}

// CommitStep stores a finished step: for a tool its observation and handles, in the same
// transaction as the committed flag.
func (b *Bridge) CommitStep(_ context.Context, task arm.TaskKey, c arm.StepCommit) error {
	kind := "tool"
	if c.Model != nil {
		kind = "model"
	}
	if err := b.hook("journal.commit_" + kind + "_before"); err != nil {
		return err
	}
	err := b.update(task, func(tx *sql.Tx, s *state) error {
		st := &s.Steps[c.Index]
		st.Committed = true
		if c.Model != nil {
			st.Model, st.Usage = c.Model, c.Usage
			return nil
		}
		obs, _ := json.Marshal(c.Tool)
		if _, err := tx.Exec(`INSERT INTO arm_obs(task,step,obs_json) VALUES(?,?,?)`, key(task), c.Index, string(obs)); err != nil {
			return err
		}
		for i, t := range c.Targets {
			raw, _ := json.Marshal(t)
			if _, err := tx.Exec(`INSERT INTO arm_handle(task,step,ord,target_json) VALUES(?,?,?,?)`, key(task), c.Index, i, string(raw)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return b.hook("journal.commit_" + kind + "_after")
}

func (b *Bridge) SaveTerminal(_ context.Context, task arm.TaskKey, code arm.TerminalOutcome) error {
	return b.update(task, func(_ *sql.Tx, s *state) error {
		s.Terminal = code
		return nil
	})
}
