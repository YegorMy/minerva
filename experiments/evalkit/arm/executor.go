package arm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// ExecConfig wires the executor's effects. All fields except ParseCitations and
// ValidateArgs are required.
type ExecConfig struct {
	Journal   StepJournal
	Admission Admission
	Model     ModelCaller
	Tools     ToolDispatcher
	// ProfileID (required, non-empty) is the pinned backend/profile identity, bound in
	// the immutable ConfigBinding and folded into the request
	// fingerprint.
	ProfileID string
	// SpecDigest is the evalkit-base digest of the full canonical ArmSpec.
	SpecDigest string
	// ParseCitations extracts cited handles from a final Answer; nil means none.
	ParseCitations func(answer []byte) ([]Handle, error)
	// ValidateArgs is the seal-compiled schema check; nil skips it. Failure is a
	// protocol_error, never a technical retry.
	ValidateArgs func(tool string, args json.RawMessage) error
}

// Exec is the Executor implementation. It holds no per-task state and is resumable:
// every decision is recomputed by replaying the arm over the journal.
type Exec struct{ cfg ExecConfig }

// NewExecutor returns an executor over cfg.
func NewExecutor(cfg ExecConfig) *Exec { return &Exec{cfg: cfg} }

type run struct {
	e       *Exec
	ctx     context.Context
	a       Arm
	spec    ArmSpec
	task    TaskKey
	in      CaseInput
	recs    []StepRecord
	binding *ResumeBinding

	committed int // committed prefix length at load
	table     *MemHandleTable
	history   []Step
	idx       int
	chain     string
	models    int
	delivered int
	checked   bool
	stateVer  int
	lastVer   int
}

// Run implements Executor.
func (e *Exec) Run(ctx context.Context, a Arm, task TaskKey, in CaseInput) (Outcome, error) {
	c := e.cfg
	if c.Journal == nil || c.Admission == nil || c.Model == nil || c.Tools == nil || c.SpecDigest == "" || c.ProfileID == "" {
		return Outcome{}, errors.New("arm: executor config incomplete")
	}
	spec := a.Spec()
	if err := spec.Validate(); err != nil {
		return Outcome{}, err
	}
	if !task.Valid() || task.CaseID != in.CaseID || task.Cell != string(spec.ID) {
		return Outcome{}, errors.New("arm: task key does not match case input and arm spec")
	}
	js, err := c.Journal.Load(ctx, task)
	if err != nil {
		return Outcome{}, err
	}
	// Begin is pure: it yields the initial state version for the config binding.
	state, dec, err := a.Begin(in)
	if err != nil {
		return Outcome{}, err
	}
	if state.Version <= 0 {
		return Outcome{}, errors.New("arm: state version must be > 0")
	}
	r := &run{e: e, ctx: ctx, a: a, spec: spec, task: task, in: in, recs: js.Steps, binding: js.Binding,
		table: NewMemHandleTable(task)}
	want := ConfigBinding{SpecDigest: c.SpecDigest, Task: task, StorePin: in.StorePin, StateVersion: state.Version, ProfileID: c.ProfileID,
		CaseSHA256: frameHash("arm/case/1", in.CaseID, in.StorePin, in.Question, in.QueryNow)}
	// 1. The immutable config binding is checked (or durably written) before anything
	// else. A mismatch is drift and mutates nothing.
	switch {
	case js.Config == nil && (len(js.Steps) > 0 || js.Terminal != ""):
		return r.drift(), nil
	case js.Config == nil:
		if err := c.Journal.BindConfig(ctx, task, want); err != nil {
			if errors.Is(err, ErrDrift) {
				return r.drift(), nil
			}
			return Outcome{}, err
		}
	case *js.Config != want:
		return r.drift(), nil
	}
	// 2. The committed prefix must be well-formed, byte-consistent and match the chain
	// binding before any arm code sees it.
	for r.committed < len(r.recs) && r.recs[r.committed].Committed {
		r.committed++
	}
	chain := ""
	for i, rec := range r.recs[:r.committed] {
		if verifyRecord(i, rec) != nil {
			return r.drift(), nil
		}
		chain = chainNext(chain, rec)
	}
	for _, rec := range r.recs[r.committed:] {
		if rec.Committed {
			return r.drift(), nil
		}
	}
	if r.committed > 0 {
		if js.Binding == nil || !js.Binding.Matches(ResumeBinding{SpecDigest: c.SpecDigest, Task: task,
			StorePin: in.StorePin, LastStepHash: chain, StateVersion: js.Binding.StateVersion}) {
			return r.drift(), nil
		}
	}
	if js.Terminal != "" {
		r.chain = chain
		return r.outcome(js.Terminal), nil
	}
	return r.loop(state, dec)
}

// verifyRecord checks the shape of one committed record and that the stored digests
// match the bytes that will actually reach the arm.
func verifyRecord(i int, rec StepRecord) error {
	id := rec.Identity
	if !rec.Committed || id.Index != i {
		return errors.New("arm: record out of place")
	}
	switch {
	case rec.Model != nil && rec.Tool == nil && id.Kind == StepModel:
		if !json.Valid(rec.Model.Payload) || rec.Model.SHA256 != hexSHA(rec.Model.Payload) ||
			len(rec.Targets) > 0 || rec.Cursor != nil {
			return errors.New("arm: model record corrupt")
		}
	case rec.Tool != nil && rec.Model == nil && id.Kind == StepTool:
		t := rec.Tool
		if !t.Code.Valid() || t.SHA256 != hexSHA(t.Result) || t.DeliveredBytes != len(t.Result) {
			return errors.New("arm: tool record corrupt")
		}
		for _, tg := range rec.Targets {
			if err := tg.Validate(); err != nil {
				return err
			}
		}
		if rec.Cursor != nil && rec.Cursor.Handle == "" {
			return errors.New("arm: cursor grant corrupt")
		}
	default:
		return errors.New("arm: record shape")
	}
	return nil
}

func (r *run) loop(state State, dec Decision) (Outcome, error) {
	for {
		if err := r.ctx.Err(); err != nil {
			return Outcome{}, err
		}
		if state.Version <= 0 {
			return Outcome{}, errors.New("arm: state version must be > 0")
		}
		r.stateVer = state.Version
		if !r.checked && r.idx >= r.committed {
			// Replay is finished and no effect has run: the checkpoint must match.
			r.checked = true
			if r.committed > 0 && !r.bindingOK() {
				return r.drift(), nil
			}
		}
		if err := ValidateDecision(dec, r.spec); err != nil {
			return r.endDecision(OutcomeProtocolError)
		}
		var obs Observation
		var out *Outcome
		var err error
		switch d := dec.(type) {
		case Stop:
			return r.endDecision(OutcomeProtocolError)
		case Final:
			return r.final(d)
		case ModelRequest:
			obs, out, err = r.modelStep(d)
		case ToolRequest:
			obs, out, err = r.toolStep(d)
		}
		if err != nil {
			return Outcome{}, err
		}
		if out != nil {
			return *out, nil
		}
		r.lastVer = state.Version
		r.idx++
		if state, dec, err = r.a.Advance(state, obs); err != nil {
			return Outcome{}, err
		}
	}
}

func (r *run) bindingOK() bool {
	if r.binding == nil {
		return false
	}
	return r.binding.Matches(ResumeBinding{SpecDigest: r.e.cfg.SpecDigest, Task: r.task, StorePin: r.in.StorePin,
		LastStepHash: r.chain, StateVersion: r.lastVer})
}

func (r *run) commitBinding(rec StepRecord) ResumeBinding {
	return ResumeBinding{SpecDigest: r.e.cfg.SpecDigest, Task: r.task, StorePin: r.in.StorePin,
		LastStepHash: chainNext(r.chain, rec), StateVersion: r.stateVer}
}

// outcome builds the Outcome from the journaled records (replayed and new alike).
func (r *run) outcome(code TerminalOutcome) Outcome {
	o := Outcome{Code: code, TranscriptSHA256: r.chain}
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

// end persists a non-final terminal (so a rerun never retries it) and returns it.
func (r *run) end(code TerminalOutcome) (Outcome, error) {
	if err := r.e.cfg.Journal.SaveTerminal(r.ctx, r.task, code); err != nil {
		return Outcome{}, err
	}
	return r.outcome(code), nil
}

// endDecision ends the task because of an ARM decision. Inside the committed prefix a
// decision that contradicts the journal is replay drift and nothing is persisted.
func (r *run) endDecision(code TerminalOutcome) (Outcome, error) {
	if r.idx < r.committed {
		return r.drift(), nil
	}
	return r.end(code)
}

func (r *run) endpDecision(code TerminalOutcome) (Observation, *Outcome, error) {
	o, err := r.endDecision(code)
	return nil, &o, err
}

func (r *run) endp(code TerminalOutcome) (Observation, *Outcome, error) {
	o, err := r.end(code)
	return nil, &o, err
}

// drift is not persisted: a wrong configuration must not poison the task.
func (r *run) drift() Outcome { return r.outcome(OutcomeDrift) }

func (r *run) driftp() (Observation, *Outcome, error) {
	o := r.drift()
	return nil, &o, nil
}

func (r *run) final(d Final) (Outcome, error) {
	if r.idx < r.committed {
		return r.drift(), nil
	}
	if r.models < 1 {
		return r.end(OutcomeProtocolError)
	}
	var parsed []Handle
	if f := r.e.cfg.ParseCitations; f != nil {
		p, err := f(d.Answer)
		if err != nil {
			return r.end(OutcomeProtocolError)
		}
		parsed = p
	}
	if err := CitationCheck(parsed, d.Cited, r.table); err != nil {
		return r.end(OutcomeProtocolError)
	}
	o := r.outcome(OutcomeFinal)
	o.TranscriptSHA256 = frameHash("arm/final/1", r.chain, string(d.Answer))
	o.Final = &d
	return o, nil
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// chainNext folds every replay-significant field of a committed record into the
// transcript chain: identity, decision payload digest, tool name/args digest, result
// digest, code, coverage, delivered bytes, store/index identity, the exact ordered
// issued targets (Span target and PartSHA256 included) and the cursor grant.
func chainNext(prev string, rec StepRecord) string {
	id := rec.Identity
	parts := []string{prev, strconv.Itoa(id.Index), string(id.Kind), id.Tool, id.RequestSHA256, id.Snapshot}
	if m := rec.Model; m != nil {
		parts = append(parts, "model", m.SHA256)
	}
	if t := rec.Tool; t != nil {
		parts = append(parts, "tool", string(t.Code), t.SHA256, strconv.FormatBool(t.Covered),
			strconv.FormatBool(t.Truncated), strconv.Itoa(t.DeliveredBytes), t.StoreIdentity, t.IndexIdentity,
			strconv.Itoa(len(rec.Targets)))
		for _, tg := range rec.Targets {
			parts = append(parts, targetKey(tg))
		}
		if c := rec.Cursor; c != nil {
			parts = append(parts, "cursor", string(c.Handle), c.Raw, string(CursorToken(c.Handle, id.Snapshot, c.Raw)))
		} else {
			parts = append(parts, "no-cursor")
		}
	}
	return frameHash("arm/chain/1", parts...)
}

// register records the step identity; ErrDrift becomes the drift outcome.
func (r *run) register(id StepIdentity) (StepRecord, *Outcome, error) {
	rec, err := r.e.cfg.Journal.Register(r.ctx, r.task, id)
	if errors.Is(err, ErrDrift) {
		o := r.drift()
		return rec, &o, nil
	}
	if err != nil {
		return rec, nil, err
	}
	if id.Index < len(r.recs) {
		r.recs[id.Index] = rec
	} else {
		r.recs = append(r.recs, rec)
	}
	return rec, nil, nil
}

// applyCommitted folds a committed record into the run: chain, counters, history and
// the handle table (targets re-issued in committed order, so resume rebuilds it).
func (r *run) applyCommitted(rec StepRecord) error {
	r.chain = chainNext(r.chain, rec)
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
	if rec.Cursor != nil {
		r.table.IssueCursor(rec.Cursor.Handle, r.in.StorePin, rec.Cursor.Raw)
	}
	r.delivered += rec.Tool.DeliveredBytes
	r.history = append(r.history, Step{Kind: StepTool, Tool: rec.Identity.Tool})
	return nil
}

func (r *run) modelStep(d ModelRequest) (Observation, *Outcome, error) {
	if OrderOK(r.history, Step{Kind: StepModel}, r.spec) != nil {
		return r.endpDecision(OutcomeProtocolError)
	}
	b, _ := json.Marshal(struct{ P, I, In, S string }{r.e.cfg.ProfileID, d.Instructions, d.Input, string(d.Schema)})
	sha := hexSHA(b)
	rec, out, err := r.register(StepIdentity{Index: r.idx, Kind: StepModel, RequestSHA256: sha, Snapshot: r.in.StorePin})
	if out != nil || err != nil {
		return nil, out, err
	}
	if rec.Committed {
		return *rec.Model, nil, r.applyCommitted(rec)
	}
	cfg := r.e.cfg
	maxRetries := r.spec.Limits.MaxTechnicalRetriesPerDecision
	for {
		if rec.Failed > maxRetries {
			return r.endp(OutcomeFailed)
		}
		att := AttemptRef{Task: r.task, Step: r.idx, Ordinal: rec.Failed}
		if err := cfg.Admission.Admit(r.ctx, att, sha, len(d.Instructions)+len(d.Input)+len(d.Schema)); err != nil {
			if errors.Is(err, ErrNotAdmitted) {
				return r.endp(OutcomeBudgetBlocked)
			}
			return nil, nil, err
		}
		res, err := cfg.Model.Call(r.ctx, att, d)
		if err != nil {
			return nil, nil, err
		}
		settle := func(s SettleStatus) error { return cfg.Admission.Settle(r.ctx, att, s) }
		switch res.Status {
		case CallOK:
			if !json.Valid(res.Payload) {
				if err := settle(SettleFailed); err != nil {
					return nil, nil, err
				}
				return r.endp(OutcomeProtocolError)
			}
			if err := settle(SettleCommitted); err != nil {
				return nil, nil, err
			}
			obs := ModelObservation{Payload: res.Payload, SHA256: hexSHA(res.Payload)}
			rec.Model, rec.Usage = &obs, res.Usage
			if err := cfg.Journal.CommitStep(r.ctx, r.task, StepCommit{Index: r.idx, Model: &obs, Usage: res.Usage,
				Binding: r.commitBinding(rec)}); err != nil {
				return nil, nil, err
			}
			rec.Committed = true
			return obs, nil, r.applyCommitted(rec)
		case CallFailedTransport:
			if err := settle(SettleFailed); err != nil {
				return nil, nil, err
			}
			if err := cfg.Journal.RecordFailure(r.ctx, r.task, r.idx); err != nil {
				return nil, nil, err
			}
			rec.Failed++
			r.recs[r.idx] = rec
		case CallUnknown:
			if err := settle(SettleUnknown); err != nil {
				return nil, nil, err
			}
			return r.endp(OutcomeUnknown)
		case CallRefused:
			if err := settle(SettleFailed); err != nil {
				return nil, nil, err
			}
			return r.endp(OutcomeFailed)
		case CallSchemaInvalid:
			if err := settle(SettleFailed); err != nil {
				return nil, nil, err
			}
			return r.endp(OutcomeProtocolError)
		default:
			return nil, nil, fmt.Errorf("arm: unknown call status %q", res.Status)
		}
	}
}

func (r *run) toolStep(d ToolRequest) (Observation, *Outcome, error) {
	if r.models >= r.spec.Limits.MaxDecisions {
		// Tool chosen on decision N: executor-only step_limit, nothing executed.
		return r.endpDecision(OutcomeStepLimit)
	}
	if OrderOK(r.history, Step{Kind: StepTool, Tool: d.Name}, r.spec) != nil {
		return r.endpDecision(OutcomeProtocolError)
	}
	args := d.EffectiveArgs()
	if f := r.e.cfg.ValidateArgs; f != nil && f(d.Name, args) != nil {
		return r.endpDecision(OutcomeProtocolError)
	}
	var fields struct {
		Handle *string `json:"handle"`
		Cursor *string `json:"cursor"`
	}
	if json.Unmarshal(args, &fields) != nil {
		return r.endpDecision(OutcomeProtocolError)
	}
	sha := hexSHA(append([]byte(d.Name+"\x00"), args...))
	rec, out, err := r.register(StepIdentity{Index: r.idx, Kind: StepTool, Tool: d.Name, RequestSHA256: sha, Snapshot: r.in.StorePin})
	if out != nil || err != nil {
		return nil, out, err
	}
	bootstrap := r.idx == 0 && r.spec.isBootstrap(d.Name)
	if rec.Committed {
		if err := r.applyCommitted(rec); err != nil {
			return nil, nil, err
		}
		return r.afterTool(*rec.Tool, bootstrap)
	}

	call := ToolCall{Name: d.Name, Args: args, Snapshot: r.in.StorePin}
	refused := false
	var handle Handle
	if fields.Handle != nil {
		handle = Handle(*fields.Handle)
		if tg, ok := r.table.Resolve(handle); ok {
			call.Target = &tg
		} else {
			refused = true
		}
	}
	if !refused && fields.Cursor != nil {
		raw, ok := ResolveCursorFor(r.table, handle, r.in.StorePin, Cursor(*fields.Cursor))
		if !ok {
			refused = true
		}
		call.RawCursor = raw
	}
	var obs ToolObservation
	var targets []HandleTarget
	var grant *CursorGrant
	if refused {
		obs = ToolObservation{Code: ToolRefused, SHA256: hexSHA(nil), StoreIdentity: r.in.StorePin}
	} else {
		res, err := r.e.cfg.Tools.Dispatch(r.ctx, call)
		if err != nil {
			return nil, nil, err
		}
		if !res.Code.Valid() {
			return nil, nil, fmt.Errorf("arm: dispatcher returned invalid code %q", res.Code)
		}
		if res.StoreIdentity != r.in.StorePin {
			return r.driftp()
		}
		if obs, targets, grant, err = r.render(res, handle, bootstrap); err != nil {
			return nil, nil, err
		}
	}
	rec.Tool, rec.Targets, rec.Cursor = &obs, targets, grant
	if err := r.e.cfg.Journal.CommitStep(r.ctx, r.task, StepCommit{Index: r.idx, Tool: &obs, Targets: targets,
		Cursor: grant, Binding: r.commitBinding(rec)}); err != nil {
		return nil, nil, err
	}
	rec.Committed = true
	if err := r.applyCommitted(rec); err != nil {
		return nil, nil, err
	}
	return r.afterTool(obs, bootstrap)
}

// ResolveCursorFor resolves a cursor against a handle; an empty handle never resolves.
func ResolveCursorFor(t HandleTable, h Handle, snapshot string, c Cursor) (string, bool) {
	if h == "" {
		return "", false
	}
	return t.ResolveCursor(h, snapshot, c)
}

// afterTool ends the task when the bootstrap step cannot feed the arm.
func (r *run) afterTool(obs ToolObservation, bootstrap bool) (Observation, *Outcome, error) {
	if bootstrap {
		switch obs.Code {
		case ToolRouteFailed:
			return r.endp(OutcomeFailed)
		case ToolRefused:
			return r.endp(OutcomeToolRefused)
		}
	}
	return obs, nil, nil
}

// render applies whole-unit truncation under the per-result, bootstrap and remaining
// total caps, assigns handles to the kept units only, and appends a bound cursor when
// it fits. Dropped candidates get no handle.
func (r *run) render(res ToolResult, callHandle Handle, bootstrap bool) (ToolObservation, []HandleTarget, *CursorGrant, error) {
	obs := ToolObservation{Code: res.Code, SHA256: hexSHA(nil), StoreIdentity: res.StoreIdentity, IndexIdentity: res.IndexIdentity}
	if res.Code != ToolOK && res.Code != ToolTruncated {
		return obs, nil, nil, nil
	}
	lim := r.spec.Limits
	capB := min(lim.MaxToolResultBytes, lim.MaxDeliveredBytes-r.delivered)
	if bootstrap {
		capB = min(capB, lim.MaxBootstrapBytes)
	}
	capB = max(capB, 0)
	all := make([]HandleTarget, len(res.Items))
	for i, it := range res.Items {
		if err := it.Target.Validate(); err != nil {
			return obs, nil, nil, err
		}
		all[i] = it.Target
	}
	hs := r.table.Preview(all)
	var buf []byte
	var kept []HandleTarget
	for i, it := range res.Items {
		line := "[" + string(hs[i]) + "] " + it.Text + "\n"
		if len(buf)+len(line) > capB {
			break
		}
		buf = append(buf, line...)
		kept = append(kept, it.Target)
	}
	truncated := len(kept) < len(res.Items) || res.Code == ToolTruncated
	var grant *CursorGrant
	if res.NextCursor != "" && !truncated {
		bind := callHandle
		if bind == "" && len(kept) > 0 {
			bind = hs[0]
		}
		if bind != "" {
			line := "next_cursor: " + string(CursorToken(bind, r.in.StorePin, res.NextCursor)) + "\n"
			if len(buf)+len(line) <= capB {
				buf = append(buf, line...)
				grant = &CursorGrant{Handle: bind, Raw: res.NextCursor}
			} else {
				truncated = true
			}
		}
	}
	obs.Code = ToolOK
	if truncated {
		obs.Code = ToolTruncated
	}
	obs.Result, obs.SHA256, obs.DeliveredBytes = buf, hexSHA(buf), len(buf)
	obs.Covered, obs.Truncated = !truncated, truncated
	return obs, kept, grant, nil
}
