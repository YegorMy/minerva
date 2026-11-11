// Package armtest provides deterministic in-memory fakes for the arm executor: journal,
// admission, model caller, tool dispatcher, crash injection and a scripted agent arm.
// It is test support only and performs no I/O.
package armtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"aluna/minerva/experiments/evalkit/arm"
)

// ErrCrash is the injected crash.
var ErrCrash = errors.New("armtest: injected crash")

// Crasher fires ErrCrash once, on occurrence After (0-based) of Point.
type Crasher struct {
	Point string
	After int
	hits  int
	fired bool
}

// Hit returns ErrCrash when the configured occurrence of point is reached.
func (c *Crasher) Hit(point string) error {
	if c == nil || c.fired || c.Point != point {
		return nil
	}
	c.hits++
	if c.hits > c.After {
		c.fired = true
		return ErrCrash
	}
	return nil
}

// MemJournal is an in-memory arm.StepJournal.
type MemJournal struct {
	mu    sync.Mutex
	Crash *Crasher
	tasks map[arm.TaskKey]*jtask
}

type jtask struct {
	recs     []arm.StepRecord
	terminal arm.TerminalOutcome
	binding  *arm.ResumeBinding
	config   *arm.ConfigBinding
}

// NewMemJournal returns an empty journal.
func NewMemJournal() *MemJournal { return &MemJournal{tasks: map[arm.TaskKey]*jtask{}} }

func (j *MemJournal) task(k arm.TaskKey) *jtask {
	t := j.tasks[k]
	if t == nil {
		t = &jtask{}
		j.tasks[k] = t
	}
	return t
}

// Records returns the stored step records. The slice is a copy but the nested pointers
// (Model, Tool, Targets) are the live ones on purpose: tests use them to corrupt the
// journal and prove that replay rejects it.
func (j *MemJournal) Records(k arm.TaskKey) []arm.StepRecord {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]arm.StepRecord(nil), j.task(k).recs...)
}

// Load implements arm.StepJournal.
func (j *MemJournal) Load(_ context.Context, k arm.TaskKey) (arm.JournalState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	t := j.task(k)
	st := arm.JournalState{Steps: append([]arm.StepRecord(nil), t.recs...), Terminal: t.terminal}
	if t.binding != nil {
		b := *t.binding
		st.Binding = &b
	}
	if t.config != nil {
		c := *t.config
		st.Config = &c
	}
	return st, nil
}

// BindConfig implements arm.StepJournal.
func (j *MemJournal) BindConfig(_ context.Context, k arm.TaskKey, b arm.ConfigBinding) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	t := j.task(k)
	if t.config == nil {
		t.config = &b
		return nil
	}
	if *t.config != b {
		return arm.ErrDrift
	}
	return nil
}

// Register implements arm.StepJournal.
func (j *MemJournal) Register(_ context.Context, k arm.TaskKey, id arm.StepIdentity) (arm.StepRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	t := j.task(k)
	if id.Index < len(t.recs) {
		if !reflect.DeepEqual(t.recs[id.Index].Identity, id) {
			return arm.StepRecord{}, arm.ErrDrift
		}
		return t.recs[id.Index], nil
	}
	if id.Index != len(t.recs) {
		return arm.StepRecord{}, fmt.Errorf("armtest: gap at step %d", id.Index)
	}
	t.recs = append(t.recs, arm.StepRecord{Identity: id})
	return t.recs[id.Index], j.Crash.Hit("journal.after_register")
}

// RecordFailure implements arm.StepJournal.
func (j *MemJournal) RecordFailure(_ context.Context, k arm.TaskKey, index int) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.task(k).recs[index].Failed++
	return nil
}

// CommitStep implements arm.StepJournal.
func (j *MemJournal) CommitStep(_ context.Context, k arm.TaskKey, c arm.StepCommit) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	kind := "model"
	if c.Tool != nil {
		kind = "tool"
	}
	if err := j.Crash.Hit("journal.commit_" + kind + "_before"); err != nil {
		return err
	}
	t := j.task(k)
	r := &t.recs[c.Index]
	if r.Committed {
		return fmt.Errorf("armtest: step %d committed twice", c.Index)
	}
	r.Committed, r.Model, r.Usage, r.Tool, r.Targets, r.Cursor = true, c.Model, c.Usage, c.Tool, c.Targets, c.Cursor
	b := c.Binding
	t.binding = &b
	return j.Crash.Hit("journal.commit_" + kind + "_after")
}

// SaveTerminal implements arm.StepJournal.
func (j *MemJournal) SaveTerminal(_ context.Context, k arm.TaskKey, code arm.TerminalOutcome) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.task(k).terminal = code
	return nil
}

// FakeAdmission is an in-memory arm.Admission. Max < 0 means unlimited.
type FakeAdmission struct {
	Max      int
	Crash    *Crasher
	Admitted map[string]bool
	Settled  map[string]arm.SettleStatus
	Held     []string
}

// NewFakeAdmission admits up to max distinct attempts (max < 0: unlimited).
func NewFakeAdmission(max int) *FakeAdmission {
	return &FakeAdmission{Max: max, Admitted: map[string]bool{}, Settled: map[string]arm.SettleStatus{}}
}

// Admit implements arm.Admission.
func (a *FakeAdmission) Admit(_ context.Context, att arm.AttemptRef, _ string, _ int) error {
	id := att.ID()
	if !a.Admitted[id] {
		if a.Max >= 0 && len(a.Admitted) >= a.Max {
			return arm.ErrNotAdmitted
		}
		a.Admitted[id] = true
	}
	return a.Crash.Hit("admission.after_admit")
}

// Settle implements arm.Admission.
func (a *FakeAdmission) Settle(_ context.Context, att arm.AttemptRef, s arm.SettleStatus) error {
	a.Settled[att.ID()] = s
	if s == arm.SettleUnknown {
		a.Held = append(a.Held, att.ID())
	}
	return nil
}

// FakeModel is a scripted, attempt-id-idempotent arm.ModelCaller. Script is keyed by
// step index, then by attempt ordinal.
type FakeModel struct {
	Script   map[int][]arm.CallResult
	Crash    *Crasher
	Paid     int
	done     map[string]arm.CallResult
	Requests map[string]arm.ModelRequest
}

// NewFakeModel returns a model with the given script.
func NewFakeModel(script map[int][]arm.CallResult) *FakeModel {
	return &FakeModel{Script: script, done: map[string]arm.CallResult{}, Requests: map[string]arm.ModelRequest{}}
}

// Call implements arm.ModelCaller.
func (m *FakeModel) Call(_ context.Context, att arm.AttemptRef, req arm.ModelRequest) (arm.CallResult, error) {
	if r, ok := m.done[att.ID()]; ok {
		return r, nil
	}
	seq := m.Script[att.Step]
	if att.Ordinal >= len(seq) {
		return arm.CallResult{}, fmt.Errorf("armtest: no script for %s", att.ID())
	}
	m.Paid++
	m.done[att.ID()] = seq[att.Ordinal]
	m.Requests[att.ID()] = req
	return seq[att.Ordinal], m.Crash.Hit("model.after_call")
}

// FakeTools is a tool dispatcher driven by Handler.
type FakeTools struct {
	Handler    func(call arm.ToolCall) arm.ToolResult
	Store      string
	Crash      *Crasher
	Dispatched []arm.ToolCall
}

// Dispatch implements arm.ToolDispatcher.
func (f *FakeTools) Dispatch(_ context.Context, call arm.ToolCall) (arm.ToolResult, error) {
	f.Dispatched = append(f.Dispatched, call)
	res := f.Handler(call)
	if res.StoreIdentity == "" {
		res.StoreIdentity = f.Store
	}
	return res, f.Crash.Hit("tools.after_dispatch")
}

// World bundles one persistent set of fakes that survives simulated restarts.
type World struct {
	Journal *MemJournal
	Adm     *FakeAdmission
	Model   *FakeModel
	Tools   *FakeTools
	Crash   *Crasher
}

// NewWorld wires the fakes to one crash injector (may be nil).
func NewWorld(script map[int][]arm.CallResult, admMax int, store string, h func(arm.ToolCall) arm.ToolResult, crash *Crasher) *World {
	w := &World{Journal: NewMemJournal(), Adm: NewFakeAdmission(admMax), Model: NewFakeModel(script),
		Tools: &FakeTools{Handler: h, Store: store}, Crash: crash}
	w.Journal.Crash, w.Adm.Crash, w.Model.Crash, w.Tools.Crash = crash, crash, crash, crash
	return w
}

// Executor builds an executor over the world's fakes.
func (w *World) Executor(specDigest string) *arm.Exec {
	return arm.NewExecutor(arm.ExecConfig{Journal: w.Journal, Admission: w.Adm, Model: w.Model, Tools: w.Tools,
		ProfileID: "profile-1", SpecDigest: specDigest, ParseCitations: ParseCited})
}
