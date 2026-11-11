package armdb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/attempt"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

// ChildKind is the rundb task kind of one child model step.
const ChildKind = "arm-model-step"

// Config wires one bridge. The arm tables are created by Init with a constant
// CREATE TABLE IF NOT EXISTS (arm_parent, arm_obs, arm_handle, arm_final), never by
// opening a G3 run.db.
type Config struct {
	DB RunDB
	// Scope is the rundb budget scope of the cell (one allocation per cell).
	Scope   string
	Backend runner.Backend
	Timeout time.Duration
	Now     func() time.Time
	// ProfileID is passed to ReserveBound.
	ProfileID string
	// Limits are the runner limits of every request of the cell; MaxInputBytes,
	// MaxOutputBytes and MaxOutputTokens are required. MaxOutputTokens also sizes the reserve.
	Limits runner.Limits
	// Price books the real cost of every dispatched attempt (required).
	Price *pricetable.Table
	// ReserveBound returns a conservative per-attempt reserve in pico-USD from the
	// profile, the actual input size in bytes (as passed to Admission.Admit) and the
	// profile's max output. It never sees a request. The input-size limit itself is
	// arm.Limits.MaxModelInputBytes, enforced by the executor before Admit.
	ReserveBound func(profileID string, inputBytes, maxOutput int) (int64, error)
	// Hook is the crash-injection seam. Points: "bridge.after_admit" (attempt running,
	// backend not yet called), "bridge.before_finish" (backend returned, nothing
	// finished), "bridge.after_finish", and around every arm commit
	// "journal.commit_model_before|after", "journal.commit_tool_before|after".
	Hook func(point string) error
}

// ParentSpec is one scheduled parent logical answer task, created at seal.
type ParentSpec struct {
	Task arm.TaskKey
	// QID is the opaque question id the judge adapter keys on.
	QID string
}

// AnswerRecord is the normalised selected-answer record of a finalized parent.
type AnswerRecord struct {
	Task        arm.TaskKey
	QID         string
	Outcome     arm.TerminalOutcome
	Envelope    []byte // empty unless Outcome == final
	EnvelopeSHA string
	// Provenance only: the child decision that produced the final; never an alias of it.
	SourceChildTask string
	SourceAttempt   string
}

// Bridge implements arm.StepJournal, arm.Admission and arm.ModelCaller over rundb plus
// attempt.RunTask (Retry=nil: the executor owns retries). One model attempt is one rundb
// child task with exactly one attempt; the parent lives only in the arm tables.
type Bridge struct {
	cfg Config
	db  RunDB

	mu      sync.Mutex
	pending map[string]pending // attempts admitted by this process, not yet called
}

type pending struct {
	adm     rundb.Admission
	reserve int64
}

// NewBridge validates cfg and returns a bridge.
func NewBridge(cfg Config) (*Bridge, error) {
	if cfg.DB == nil || cfg.Scope == "" || cfg.Backend == nil || cfg.Timeout <= 0 || cfg.ProfileID == "" || cfg.ReserveBound == nil || cfg.Price == nil ||
		cfg.Limits.MaxInputBytes <= 0 || cfg.Limits.MaxOutputBytes <= 0 || cfg.Limits.MaxOutputTokens <= 0 {
		return nil, errors.New("armdb: incomplete config")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Bridge{cfg: cfg, db: cfg.DB, pending: map[string]pending{}}, nil
}

// Init creates the arm tables (idempotent).
func (b *Bridge) Init() error {
	return b.db.WithTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(schema)
		return err
	})
}

// Seal creates the scheduled parents (the denominator) idempotently.
func (b *Bridge) Seal(parents []ParentSpec) error {
	return b.db.WithTx(func(tx *sql.Tx) error {
		for _, p := range parents {
			if !p.Task.Valid() || p.QID == "" {
				return fmt.Errorf("armdb: bad parent %+v", p)
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO arm_parent(task,scope,qid) VALUES(?,?,?)`, key(p.Task), b.cfg.Scope, p.QID); err != nil {
				return err
			}
		}
		return nil
	})
}

// Journal is the durable arm.StepJournal.
func (b *Bridge) Journal() arm.StepJournal { return b }

// Admission is the arm.Admission. Restart starts here: the durable attempt for the
// AttemptRef is read first (finished: replay; running: recovered to unknown), and only
// then, if there is none, is a new attempt admitted.
func (b *Bridge) Admission() arm.Admission { return b }

// Model is the arm.ModelCaller: exactly one attempt per call; results come from storage
// on restart.
func (b *Bridge) Model() arm.ModelCaller { return b }

func (b *Bridge) hook(point string) error {
	if b.cfg.Hook == nil {
		return nil
	}
	return b.cfg.Hook(point)
}

// Admit reserves budget for the attempt. The child task id is the attempt id.
func (b *Bridge) Admit(_ context.Context, att arm.AttemptRef, requestSHA string, inputBytes int) error {
	id := att.ID()
	err := b.db.AddTasks([]rundb.TaskSpec{{TaskID: id, Kind: ChildKind, Scope: b.cfg.Scope, Cell: att.Task.Cell,
		RequestSHA: ident.SHA256(requestSHA), State: rundb.StateUnrun}})
	if err != nil {
		return err
	}
	rows, err := b.db.Attempts(id)
	if err != nil {
		return err
	}
	if len(rows) > 0 { // restart: never a second reserve
		if rows[len(rows)-1].Status == string(rundb.StateRunning) {
			_, err = b.db.RecoverRunning(b.cfg.Now()) // the call may have been sent: unknown, reserve held
		}
		return err
	}
	reserve, err := b.cfg.ReserveBound(b.cfg.ProfileID, inputBytes, b.cfg.Limits.MaxOutputTokens)
	if err != nil {
		return err
	}
	adm, err := b.db.Admit(rundb.AdmitIn{TaskID: id, RunnerFP: requestSHA, ReservePico: reserve, Now: b.cfg.Now()})
	if errors.Is(err, rundb.ErrNotDispatchable) || ident.CodeOf(err) == ident.CodeBudget {
		return arm.ErrNotAdmitted
	}
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.pending[id] = pending{adm, reserve}
	b.mu.Unlock()
	return b.hook("bridge.after_admit")
}

// Settle does nothing: attempt.RunTask's Finish already settled the attempt, and an
// unknown one keeps its reserve.
func (b *Bridge) Settle(context.Context, arm.AttemptRef, arm.SettleStatus) error { return nil }

// admitted lets attempt.RunTask use the admission Admit already made.
type admitted struct {
	db  RunDB
	adm rundb.Admission
}

func (a admitted) Admit(rundb.AdmitIn) (rundb.Admission, error) { return a.adm, nil }
func (a admitted) Finish(in rundb.FinishIn) (bool, error)       { return a.db.Finish(in) }

// hookFailure carries a Hook error out of attempt.Options.Classify, which cannot return one.
type hookFailure struct{ err error }

// Call runs the admitted attempt if there is one, then returns the stored result.
func (b *Bridge) Call(ctx context.Context, att arm.AttemptRef, req arm.ModelRequest) (arm.CallResult, error) {
	id := att.ID()
	b.mu.Lock()
	p, fresh := b.pending[id]
	delete(b.pending, id)
	b.mu.Unlock()
	if fresh {
		if err := b.run(ctx, id, p, req); err != nil {
			return arm.CallResult{}, err
		}
	}
	rows, err := b.db.Attempts(id)
	if err != nil {
		return arm.CallResult{}, err
	}
	if len(rows) == 0 {
		return arm.CallResult{}, fmt.Errorf("armdb: attempt %s was not admitted", id)
	}
	return resultOf(rows[len(rows)-1])
}

func (b *Bridge) run(ctx context.Context, id string, p pending, req arm.ModelRequest) (err error) {
	defer func() {
		if r := recover(); r != nil {
			h, ok := r.(hookFailure)
			if !ok {
				panic(r)
			}
			err = h.err
		}
	}()
	task := attempt.Task{TaskID: id, ReservePico: p.reserve, Request: runner.Request{
		TaskID: id, Instructions: req.Instructions, Input: req.Input, Schema: req.Schema,
		Limits: b.cfg.Limits}}
	return attempt.RunTask(ctx, admitted{b.db, p.adm}, b.cfg.Backend, task, attempt.Options{
		Timeout: b.cfg.Timeout,
		Now:     b.cfg.Now,
		Classify: func(_ rundb.Admission, res runner.Result, runErr error) rundb.FinishIn {
			if err := b.hook("bridge.before_finish"); err != nil {
				panic(hookFailure{err})
			}
			return b.classify(res, runErr)
		},
		AfterFinish: func(rundb.Admission, rundb.FinishIn) error { return b.hook("bridge.after_finish") },
	})
}

// classify maps a runner result to the rundb outcome. A dispatched attempt is booked at
// its priced cost (unpriced: unknown, the reserve stays held); an attempt that was never
// sent costs nothing; an unknown outcome keeps its reserve.
func (b *Bridge) classify(res runner.Result, runErr error) rundb.FinishIn {
	in := rundb.FinishIn{ErrorCode: string(res.ErrorCode)}
	priced := func() { in.CostPico, in.CostKnown = b.cfg.Price.Cost(b.cfg.Backend.Profile(), res.Usage) }
	switch {
	case runErr != nil:
		in.Status, in.CostKnown = string(rundb.StateFailed), true
	case res.Status == runner.StatusOK:
		priced()
		in.Status, in.OutputJSON, in.OutputSHA = string(rundb.StateAccepted), string(res.Payload), ident.HashBytes(res.Payload)
	case res.Status == runner.StatusUnknown:
		in.Status = string(rundb.StateUnknown)
	case res.Status == runner.StatusCancelled:
		if res.Usage.ProviderRequests != nil && *res.Usage.ProviderRequests == 0 {
			in.Status, in.CostKnown = rundb.StatusCancelled, true // never dispatched: the reserve is released
			break
		}
		// Cancelled after dispatch (rundb's cancelled status ignores cost): priced failure, else unknown.
		priced()
		in.Status = string(rundb.StateFailed)
		if !in.CostKnown {
			in.Status = string(rundb.StateUnknown)
		}
	case isProtocolError(res.ErrorCode):
		priced()
		in.Status = string(rundb.StateProtocolError)
	default:
		priced()
		in.Status = string(rundb.StateFailed)
	}
	return in
}

func isProtocolError(c runner.ErrorCode) bool {
	switch c {
	case runner.CodeMalformedJSON, runner.CodeMalformedResponse, runner.CodeSchemaViolation, runner.CodeOutputTooLarge,
		runner.CodeTruncated, runner.CodeToolCall:
		return true
	}
	return false
}

// resultOf turns a finished attempt row into the executor's call result.
func resultOf(a rundb.AttemptRow) (arm.CallResult, error) {
	usage, _ := json.Marshal(a.Usage)
	r := arm.CallResult{Usage: usage}
	switch a.Status {
	case string(rundb.StateAccepted):
		r.Status, r.Payload = arm.CallOK, []byte(a.OutputJSON)
	case string(rundb.StateUnknown):
		r.Status = arm.CallUnknown
	case string(rundb.StateProtocolError):
		r.Status = arm.CallSchemaInvalid
	case string(rundb.StateFailed), rundb.StatusCancelled:
		r.Status = arm.CallRefused // failed or cancelled, not retried
		if a.ErrorCode == string(runner.CodeTransport) {
			r.Status = arm.CallFailedTransport
		}
	default:
		return r, fmt.Errorf("armdb: attempt %s is %s, not finished", a.ID, a.Status)
	}
	return r, nil
}

// FinalizeParent atomically and idempotently records the terminal outcome and, for a
// final, the answer envelope of a parent. A differing repeat is arm.ErrDrift.
func (b *Bridge) FinalizeParent(task arm.TaskKey, out arm.Outcome) error {
	var envelope []byte
	var srcTask, srcAttempt string
	if out.Code == arm.OutcomeFinal {
		if out.Final == nil {
			return errors.New("armdb: final outcome without an answer")
		}
		envelope = out.Final.Answer
		var err error
		if srcTask, srcAttempt, err = b.source(task); err != nil {
			return err
		}
	}
	return b.db.WithTx(func(tx *sql.Tx) error {
		var code string
		var old []byte
		err := tx.QueryRow(`SELECT outcome, envelope FROM arm_final WHERE task=?`, key(task)).Scan(&code, &old)
		switch {
		case err == nil:
			if code != string(out.Code) || !bytes.Equal(old, envelope) {
				return arm.ErrDrift
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		_, err = tx.Exec(`INSERT INTO arm_final(task,outcome,envelope,envelope_sha,source_child_task,source_attempt) VALUES(?,?,?,?,?,?)`,
			key(task), string(out.Code), envelope, string(ident.HashBytes(envelope)), srcTask, srcAttempt)
		return err
	})
}

// source finds the accepted child attempt of the last model decision of a parent: the
// decision the final answer came from.
func (b *Bridge) source(task arm.TaskKey) (childTask, attemptID string, err error) {
	last := -1
	err = b.db.WithTx(func(tx *sql.Tx) error {
		s, err := load(tx, task)
		for _, st := range s.Steps {
			if st.Model != nil {
				last = st.ID.Index
			}
		}
		return err
	})
	if err != nil {
		return "", "", err
	}
	tasks, err := b.db.Tasks(b.cfg.Scope)
	if err != nil {
		return "", "", err
	}
	byID := map[string]rundb.TaskRow{}
	for _, t := range tasks {
		byID[t.TaskID] = t
	}
	for ordinal := 0; ; ordinal++ {
		t, ok := byID[arm.AttemptRef{Task: task, Step: last, Ordinal: ordinal}.ID()]
		if !ok {
			return "", "", fmt.Errorf("armdb: no accepted model attempt for step %d of %+v", last, task)
		}
		if t.State == rundb.StateAccepted {
			return t.TaskID, t.SelectedAttemptID, nil
		}
	}
}

// Export reads the finalized parents of a scope (db may be an OpenReadOnly handle).
func Export(db RunDB, scope string) ([]AnswerRecord, error) {
	var out []AnswerRecord
	err := db.WithTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT p.task, p.qid, f.outcome, f.envelope, f.envelope_sha, f.source_child_task, f.source_attempt
			FROM arm_parent p JOIN arm_final f ON f.task = p.task WHERE p.scope=? ORDER BY p.rowid`, scope)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r AnswerRecord
			var task, outcome string
			if err := rows.Scan(&task, &r.QID, &outcome, &r.Envelope, &r.EnvelopeSHA, &r.SourceChildTask, &r.SourceAttempt); err != nil {
				return err
			}
			r.Outcome = arm.TerminalOutcome(outcome)
			if err := json.Unmarshal([]byte(task), &r.Task); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}
