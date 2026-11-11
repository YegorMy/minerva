package arm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// ExecConfig wires the executor's effects. ParseCitations may be nil (no citations).
type ExecConfig struct {
	Journal   StepJournal
	Admission Admission
	Model     ModelCaller
	Tools     ToolDispatcher
	// ProfileID is the pinned backend/profile identity (required). It is part of the
	// ConfigBinding and of every request fingerprint.
	ProfileID string
	// SpecDigest is the digest of the full canonical ArmSpec (required), computed by the
	// caller; it is part of the ConfigBinding.
	SpecDigest string
	// ParseCitations extracts the cited handles from a final Answer.
	ParseCitations func(answer []byte) ([]Handle, error)
}

// Outcome is the result of one task. Counters come from the journal, so a resumed run
// reports the same numbers as an uninterrupted one.
type Outcome struct {
	Code  TerminalOutcome `json:"code"`
	Final *Final          `json:"final,omitempty"` // set only when Code == OutcomeFinal
	// Decisions counts committed model decisions, the one that returned final included.
	Decisions int `json:"decisions"`
	// ToolCalls counts committed tool steps, bootstrap included.
	ToolCalls int `json:"tool_calls"`
	// DeliveredBytes sums delivered retrieval bytes, repeats included.
	DeliveredBytes int `json:"delivered_bytes"`
	// Retries counts failed technical attempts.
	Retries int `json:"retries"`
}

// Exec runs an Arm over one task. It owns every effect: admission before each paid
// attempt, retries, unknown handling, limits and the journal. It is resumable: a rerun
// replays committed steps from the journal without calling the model or a tool again.
type Exec struct{ cfg ExecConfig }

// NewExecutor returns an executor over cfg.
func NewExecutor(cfg ExecConfig) *Exec { return &Exec{cfg: cfg} }

type run struct {
	cfg       ExecConfig
	ctx       context.Context
	a         Arm
	spec      ArmSpec
	task      TaskKey
	in        CaseInput
	recs      []StepRecord // journaled steps, replayed and new
	table     *HandleTable
	history   []Step
	idx       int // next step index
	models    int // committed model decisions
	delivered int // committed delivered bytes
}

// Run drives the arm to a terminal outcome. task.CaseID must equal in.CaseID and
// task.Cell the arm's spec ID.
func (e *Exec) Run(ctx context.Context, a Arm, task TaskKey, in CaseInput) (Outcome, error) {
	c := e.cfg
	if c.Journal == nil || c.Admission == nil || c.Model == nil || c.Tools == nil || c.SpecDigest == "" || c.ProfileID == "" {
		return Outcome{}, errors.New("arm: executor config incomplete")
	}
	spec := a.Spec()
	if err := spec.Validate(); err != nil {
		return Outcome{}, err
	}
	if spec.Limits.MaxModelInputBytes <= 0 {
		return Outcome{}, errors.New("arm: Limits.MaxModelInputBytes must be > 0")
	}
	if !task.Valid() || task.CaseID != in.CaseID || task.Cell != string(spec.ID) {
		return Outcome{}, errors.New("arm: task key does not match case input and arm spec")
	}
	js, err := c.Journal.Load(ctx, task)
	if err != nil {
		return Outcome{}, err
	}
	r := &run{cfg: c, ctx: ctx, a: a, spec: spec, task: task, in: in, recs: js.Steps, table: NewHandleTable()}

	// The configuration is stored before the first effect and compared on every run.
	want := ConfigBinding{SpecDigest: c.SpecDigest, ProfileID: c.ProfileID, Task: task, StorePin: in.StorePin,
		CaseSHA256: frameHash("arm/case/1", in.CaseID, in.StorePin, in.Question, in.QueryNow)}
	switch {
	case js.Config == nil && (len(js.Steps) > 0 || js.Terminal != ""):
		return r.outcome(OutcomeDrift), nil
	case js.Config == nil:
		if err := c.Journal.BindConfig(ctx, task, want); err != nil {
			if errors.Is(err, ErrDrift) {
				return r.outcome(OutcomeDrift), nil
			}
			return Outcome{}, err
		}
	case *js.Config != want:
		return r.outcome(OutcomeDrift), nil
	}
	if js.Terminal != "" {
		return r.outcome(js.Terminal), nil
	}

	state, dec, err := a.Begin(in)
	if err != nil {
		return Outcome{}, err
	}
	return r.loop(state, dec)
}

func (r *run) loop(state State, dec Decision) (Outcome, error) {
	for {
		if err := r.ctx.Err(); err != nil {
			return Outcome{}, err
		}
		if err := ValidateDecision(dec, r.spec); err != nil {
			return r.end(OutcomeProtocolError)
		}
		var obs Observation
		var done *Outcome
		var err error
		switch d := dec.(type) {
		case Stop:
			return r.end(OutcomeProtocolError)
		case Final:
			return r.final(d)
		case ModelRequest:
			obs, done, err = r.modelStep(d)
		case ToolRequest:
			obs, done, err = r.toolStep(d)
		}
		if err != nil {
			return Outcome{}, err
		}
		if done != nil {
			return *done, nil
		}
		r.idx++
		if state, dec, err = r.a.Advance(state, obs); err != nil {
			return Outcome{}, err
		}
	}
}

// outcome builds an Outcome with the counters of the journaled steps.
func (r *run) outcome(code TerminalOutcome) Outcome {
	o := Outcome{Code: code}
	for _, rec := range r.recs {
		o.Retries += rec.Failed
		if !rec.Committed {
			continue
		}
		if rec.Model != nil {
			o.Decisions++
		}
		if rec.Tool != nil {
			o.ToolCalls++
			o.DeliveredBytes += rec.Tool.DeliveredBytes
		}
	}
	return o
}

// end saves a terminal (so a rerun never retries it) and returns it. Drift is never
// saved: a wrong configuration must not damage the task.
func (r *run) end(code TerminalOutcome) (Outcome, error) {
	if err := r.cfg.Journal.SaveTerminal(r.ctx, r.task, code); err != nil {
		return Outcome{}, err
	}
	return r.outcome(code), nil
}

// stop is end for the step functions.
func (r *run) stop(code TerminalOutcome) (Observation, *Outcome, error) {
	o, err := r.end(code)
	return nil, &o, err
}

func (r *run) drift() (Observation, *Outcome, error) {
	o := r.outcome(OutcomeDrift)
	return nil, &o, nil
}

func (r *run) final(d Final) (Outcome, error) {
	if r.models < 1 {
		return r.end(OutcomeProtocolError)
	}
	var parsed []Handle
	if r.cfg.ParseCitations != nil {
		p, err := r.cfg.ParseCitations(d.Answer)
		if err != nil {
			return r.end(OutcomeProtocolError)
		}
		parsed = p
	}
	if err := CitationCheck(parsed, d.Cited, r.table); err != nil {
		return r.end(OutcomeProtocolError)
	}
	o := r.outcome(OutcomeFinal)
	o.Final = &d
	return o, nil
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// register records the step identity before it runs. A committed record means replay.
func (r *run) register(id StepIdentity) (StepRecord, error) {
	rec, err := r.cfg.Journal.Register(r.ctx, r.task, id)
	if err != nil {
		return rec, err
	}
	if id.Index < len(r.recs) {
		r.recs[id.Index] = rec
	} else {
		r.recs = append(r.recs, rec)
	}
	return rec, nil
}

// committed folds a committed step into the run state: counters, history, and for a
// tool the issued handles (re-issued in order, so a resume rebuilds the table).
func (r *run) committed(rec StepRecord) error {
	r.recs[rec.Identity.Index] = rec
	if rec.Model != nil {
		r.models++
		r.history = append(r.history, Step{Kind: StepModel})
		return nil
	}
	for _, t := range rec.Targets {
		if _, err := r.table.Issue(t); err != nil {
			return err
		}
	}
	r.delivered += rec.Tool.DeliveredBytes
	r.history = append(r.history, Step{Kind: StepTool, Tool: rec.Identity.Tool})
	return nil
}

func (r *run) modelStep(d ModelRequest) (Observation, *Outcome, error) {
	if OrderOK(r.history, Step{Kind: StepModel}, r.spec) != nil {
		return r.stop(OutcomeProtocolError)
	}
	size := len(d.Instructions) + len(d.Input) + len(d.Schema)
	if size > r.spec.Limits.MaxModelInputBytes {
		return r.stop(OutcomeProtocolError) // before registration, reserve and call
	}
	b, _ := json.Marshal(struct{ P, I, In, S string }{r.cfg.ProfileID, d.Instructions, d.Input, string(d.Schema)})
	sha := hexSHA(b)
	rec, err := r.register(StepIdentity{Index: r.idx, Kind: StepModel, RequestSHA256: sha, Snapshot: r.in.StorePin})
	if errors.Is(err, ErrDrift) {
		return r.drift()
	}
	if err != nil {
		return nil, nil, err
	}
	if rec.Committed {
		return *rec.Model, nil, r.committed(rec)
	}
	for {
		if rec.Failed > r.spec.Limits.MaxTechnicalRetriesPerDecision {
			return r.stop(OutcomeFailed)
		}
		att := AttemptRef{Task: r.task, Step: r.idx, Ordinal: rec.Failed}
		if err := r.cfg.Admission.Admit(r.ctx, att, sha, size); err != nil {
			if errors.Is(err, ErrNotAdmitted) {
				return r.stop(OutcomeBudgetBlocked)
			}
			return nil, nil, err
		}
		res, err := r.cfg.Model.Call(r.ctx, att, d)
		if err != nil {
			return nil, nil, err
		}
		if res.Status == CallOK && !json.Valid(res.Payload) {
			res.Status = CallSchemaInvalid
		}
		if err := r.cfg.Admission.Settle(r.ctx, att, settleOf(res.Status)); err != nil {
			return nil, nil, err
		}
		switch res.Status {
		case CallOK:
			obs := ModelObservation{Payload: res.Payload}
			if err := r.cfg.Journal.CommitStep(r.ctx, r.task, StepCommit{Index: r.idx, Model: &obs, Usage: res.Usage}); err != nil {
				return nil, nil, err
			}
			rec.Model, rec.Usage, rec.Committed = &obs, res.Usage, true
			return obs, nil, r.committed(rec)
		case CallFailedTransport: // the only retried status
			if err := r.cfg.Journal.RecordFailure(r.ctx, r.task, r.idx); err != nil {
				return nil, nil, err
			}
			rec.Failed++
			r.recs[r.idx] = rec
		case CallUnknown:
			return r.stop(OutcomeUnknown) // never resent; the reserve stays held
		case CallRefused:
			return r.stop(OutcomeFailed)
		case CallSchemaInvalid:
			return r.stop(OutcomeProtocolError)
		default:
			return nil, nil, fmt.Errorf("arm: unknown call status %q", res.Status)
		}
	}
}

func settleOf(s CallStatus) SettleStatus {
	switch s {
	case CallOK:
		return SettleCommitted
	case CallUnknown:
		return SettleUnknown
	}
	return SettleFailed
}

func (r *run) toolStep(d ToolRequest) (Observation, *Outcome, error) {
	if r.models >= r.spec.Limits.MaxDecisions {
		return r.stop(OutcomeStepLimit) // tool chosen on decision N: not executed
	}
	if OrderOK(r.history, Step{Kind: StepTool, Tool: d.Name}, r.spec) != nil {
		return r.stop(OutcomeProtocolError)
	}
	args := d.EffectiveArgs()
	var fields struct {
		Handle *string `json:"handle"`
	}
	if json.Unmarshal(args, &fields) != nil {
		return r.stop(OutcomeProtocolError)
	}
	rec, err := r.register(StepIdentity{Index: r.idx, Kind: StepTool, Tool: d.Name,
		RequestSHA256: hexSHA(append([]byte(d.Name+"\x00"), args...)), Snapshot: r.in.StorePin})
	if errors.Is(err, ErrDrift) {
		return r.drift()
	}
	if err != nil {
		return nil, nil, err
	}
	bootstrap := r.idx == 0 && r.spec.isBootstrap(d.Name)
	if rec.Committed {
		if err := r.committed(rec); err != nil {
			return nil, nil, err
		}
		return r.afterTool(*rec.Tool, bootstrap)
	}

	// The model may only name handles that were issued in this task.
	call := ToolCall{Name: d.Name, Args: args, Snapshot: r.in.StorePin}
	refused := false
	if fields.Handle != nil {
		if tg, ok := r.table.Resolve(Handle(*fields.Handle)); ok {
			call.Target = &tg
		} else {
			refused = true
		}
	}
	obs := ToolObservation{Code: ToolRefused, StoreIdentity: r.in.StorePin}
	var targets []HandleTarget
	if !refused {
		res, err := r.cfg.Tools.Dispatch(r.ctx, call)
		if err != nil {
			return nil, nil, err
		}
		if !res.Code.Valid() {
			return nil, nil, fmt.Errorf("arm: dispatcher returned invalid code %q", res.Code)
		}
		if res.StoreIdentity != r.in.StorePin {
			return r.drift() // the store changed under a task
		}
		if obs, targets, err = r.render(res, bootstrap); err != nil {
			return nil, nil, err
		}
	}
	if err := r.cfg.Journal.CommitStep(r.ctx, r.task, StepCommit{Index: r.idx, Tool: &obs, Targets: targets}); err != nil {
		return nil, nil, err
	}
	rec.Tool, rec.Targets, rec.Committed = &obs, targets, true
	if err := r.committed(rec); err != nil {
		return nil, nil, err
	}
	return r.afterTool(obs, bootstrap)
}

// afterTool ends the task when the bootstrap step cannot feed the arm.
func (r *run) afterTool(obs ToolObservation, bootstrap bool) (Observation, *Outcome, error) {
	if bootstrap && obs.Code == ToolRouteFailed {
		return r.stop(OutcomeFailed)
	}
	if bootstrap && obs.Code == ToolRefused {
		return r.stop(OutcomeToolRefused)
	}
	return obs, nil, nil
}

// render keeps whole items while they fit the per-result, bootstrap and remaining total
// caps. Dropped items get no handle and are reported as ToolTruncated. A line is
// "[hN] text\n"; the cap counts the whole line.
func (r *run) render(res ToolResult, bootstrap bool) (ToolObservation, []HandleTarget, error) {
	obs := ToolObservation{Code: res.Code, StoreIdentity: res.StoreIdentity, IndexIdentity: res.IndexIdentity}
	if res.Code != ToolOK && res.Code != ToolTruncated {
		return obs, nil, nil
	}
	lim := r.spec.Limits
	capB := min(lim.MaxToolResultBytes, lim.MaxDeliveredBytes-r.delivered)
	if bootstrap {
		capB = min(capB, lim.MaxBootstrapBytes)
	}
	targets := make([]HandleTarget, len(res.Items))
	for i, it := range res.Items {
		if err := it.Target.Validate(); err != nil {
			return obs, nil, err
		}
		targets[i] = it.Target
	}
	handles := r.table.Preview(targets)
	var buf []byte
	kept := 0
	for i, it := range res.Items {
		line := "[" + string(handles[i]) + "] " + it.Text + "\n"
		if len(buf)+len(line) > capB {
			break
		}
		buf = append(buf, line...)
		kept++
	}
	truncated := kept < len(res.Items) || res.Code == ToolTruncated
	obs.Code = ToolOK
	if truncated {
		obs.Code = ToolTruncated
	}
	obs.Result, obs.DeliveredBytes = buf, len(buf)
	obs.Covered, obs.Truncated = !truncated, truncated
	return obs, targets[:kept], nil
}
