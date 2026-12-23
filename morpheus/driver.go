package morpheus

// RFC-014 P2.4a: the Driver walks a job's scope: source catch-up,
// EnsureWork per window, then Executor.RunWindow / Resume / ApplyWindow. It owns no storage
// logic and no model call of its own. The processing lease is the Executor's per-job session
// (one AcquireProcessingLease per job, renewed before every publication and by heartbeat); the
// Driver never touches the lease so that all windows share that one fence.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// DriverStore is the set of storage seams the Driver really uses.
type DriverStore interface {
	Store
	storage.ApplyStore
	storage.SourceObserver
	CreateJob(ctx context.Context, auth model.Auth, spec model.JobSpec) (model.JobRecord, error)
	RecordObserved(ctx context.Context, auth model.Auth, m model.SourceManifest, seq int64) (model.ConversationProgress, error)
	RecordJobPlan(ctx context.Context, auth model.Auth, jobID, conversationID string, wins []model.WindowRef) error
	RecordedSourceDigests(ctx context.Context, auth model.Auth, space, conversationID string) ([]string, error)
	ListJobWork(ctx context.Context, auth model.Auth, jobID string) ([]model.WorkRecord, error)
	RecordWindowReason(ctx context.Context, auth model.Auth, we model.WorkEpoch, reason model.ReasonCode) error
	EnsureWork(ctx context.Context, auth model.Auth, jobID string, w model.WorkSpec) (model.WorkRecord, bool, error)
}

// DriverConfig configures a Driver. Spec is nil on resume (the pins come from the stored job).
type DriverConfig struct {
	Auth        model.Auth
	Space       string
	JobID       string // "" with Spec: create a new job
	Scope       []string
	Spec        *model.JobSpec
	Concurrency int // 1 (default) through 32; generation only, apply stays ordered
	Timeout     time.Duration
	// Eval opt-in: repeat a first transport-unknown once, keeping its reserve held.
	// The job must pin a metered Budget with MaxCallsPerWork=2.
	RetryUnknownTransportOnce bool
}

// SourceSkip is a scope conversation that was not dispatched because its source is not ok.
type SourceSkip struct {
	ConversationID string
	Status         model.ReadStatus
	Reason         model.ReasonCode
}

// JobSummary says what the run did; the durable state is read back with the status snapshot.
type JobSummary struct {
	JobID     string
	Created   bool
	Windows   int
	Dispatch  int // windows handed to RunWindow
	Applied   int // windows ApplyWindow reported done
	Skipped   []SourceSkip
	Refusals  map[model.ReasonCode]int // per-window refusals by reason
	Interrupt bool

	Unconfirmed int      // measured results whose accounting could not be confirmed (pending)
	Held        []string // conversations held before admission (installed source changed)
	LeaseLost   bool     // the job lease was lost: the run stopped, the rest of the plan stays holes
	Busy        bool     // another live holder owns the job lease: nothing was touched
}

// Driver drives one job.
type Driver struct {
	ex *Executor
	st DriverStore
	c  DriverConfig
}

// NewDriver validates the configuration.
func NewDriver(ex *Executor, st DriverStore, c DriverConfig) (*Driver, error) {
	if ex == nil || st == nil {
		return nil, fmt.Errorf("morpheus: driver needs an executor and a store: %w", model.ErrInvalid)
	}
	if c.Concurrency == 0 {
		c.Concurrency = 1
	}
	if c.Concurrency < 1 || c.Concurrency > 32 {
		return nil, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	if c.Auth.Principal == "" || c.Space == "" {
		return nil, fmt.Errorf("morpheus: driver needs an authenticated principal and a space: %w", model.ErrInvalid)
	}
	if c.Spec == nil && c.JobID == "" {
		return nil, fmt.Errorf("morpheus: driver needs a job id or a job spec: %w", model.ErrInvalid)
	}
	return &Driver{ex: ex, st: st, c: c}, nil
}

// Run creates (or loads and verifies) the job and drives every window: fresh windows are
// dispatched once, durable ones are completed from state, mapped ones are applied.
func (d *Driver) Run(ctx context.Context) (JobSummary, error) { return d.drive(ctx, true, false) }

// Resume finishes an existing job from its pins: never-started windows stay holes and
// durable outputs are not regenerated. The eval opt-in may repeat a first transport-unknown.
func (d *Driver) Resume(ctx context.Context) (JobSummary, error) { return d.drive(ctx, false, false) }

// Plan records source observations and work identities without generation,
// admission or reservations. Batch preparation uses the same source policy and cuts.
func (d *Driver) Plan(ctx context.Context) (JobSummary, error) { return d.drive(ctx, true, true) }

func (d *Driver) job(ctx context.Context, run bool) (model.JobRecord, bool, error) {
	if d.c.JobID == "" {
		if !run || d.c.Spec == nil {
			return model.JobRecord{}, false, fmt.Errorf("morpheus: resume needs a job id: %w", model.ErrInvalid)
		}
		rec, err := d.st.CreateJob(ctx, d.c.Auth, *d.c.Spec)
		return rec, true, err
	}
	rec, err := d.st.LoadJob(ctx, d.c.Auth, d.c.JobID)
	if err != nil {
		return rec, false, err
	}
	if rec.SpaceID != d.c.Space {
		return rec, false, model.ErrDenied
	}
	if s := d.c.Spec; s != nil { // verify the pins an existing job was created with
		if rec.ConfigID != s.ConfigID || rec.LedgerID != s.LedgerID || rec.PriceTableID != s.PriceTableID || !rec.Budget.Equal(s.Budget) || !sameScope(rec.Scope, s.Scope) {
			return rec, false, model.Reasoned(model.ErrInvalid, model.ReasonConfigMismatch)
		}
	}
	return rec, false, nil
}

func sameScope(a, b []string) bool {
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

func (d *Driver) drive(ctx context.Context, run, planOnly bool) (JobSummary, error) {
	job, created, err := d.job(ctx, run)
	sum := JobSummary{JobID: job.ID, Created: created, Refusals: map[model.ReasonCode]int{}}
	if err != nil {
		return sum, err
	}
	if d.c.RetryUnknownTransportOnce && (job.Budget.Mode != model.BudgetMetered || job.Budget.MaxCallsPerWork != 2) {
		return sum, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	// One processing lease for the whole run, renewed continuously (also between windows) and
	// shared by every window: the fence the Executor publishes under is this one.
	// Plan dispatches, claims and publishes nothing: EnsureWork, RecordJobPlan and RecordObserved
	// carry no fence, and the store's single-writer lock already excludes other processes. So it
	// takes no lease, and a long source read cannot make it lose one.
	var js *JobSession
	if !planOnly {
		js, err = d.ex.StartJob(ctx, job.ID)
		if err != nil {
			if isBusy(err) {
				sum.Busy = true
				sum.Refusals[reasonOf(err, "")]++
				return sum, nil // another live holder: nothing was touched, every window stays what it was
			}
			return sum, err
		}
		defer js.Close()
	}
	scope := append([]string(nil), job.Scope...)
	sort.Strings(scope)

	// Pass 0 (metadata only): the source status of every scope conversation. A conversation
	// that is not readable is a skip and never dispatched; an installed conversation whose
	// source changed is held before any admission (replacement is a later slice).
	ok := map[string]model.Observation{}
	blocked := map[string]bool{}
	for _, conv := range scope {
		if err := ctx.Err(); err != nil {
			sum.Interrupt = true
			return sum, err
		}
		obs, err := d.st.ReadObservation(ctx, d.c.Auth, job.SpaceID, conv)
		if err != nil {
			return sum, err
		}
		if obs.Status != model.ReadOK {
			if err := d.st.MarkSourceStatus(ctx, d.c.Auth, job.SpaceID, conv, obs.Status, obs.Reason, obs.Seq); err != nil && !isStaleObservation(err) {
				return sum, err
			}
			sum.Skipped = append(sum.Skipped, SourceSkip{ConversationID: conv, Status: obs.Status, Reason: obs.Reason})
			blocked[conv] = true
			continue
		}
		if run {
			installed, ierr := d.st.RecordedSourceDigests(ctx, d.c.Auth, job.SpaceID, conv)
			if ierr != nil {
				return sum, ierr
			}
			if installedUnderOtherSource(installed, obs.Manifest.ComputeSourceDigest()) {
				if err := d.st.MarkSourceStatus(ctx, d.c.Auth, job.SpaceID, conv, model.ReadUnavailable, model.ReasonHeldPolicyDisabled, obs.Seq); err != nil && !isStaleObservation(err) {
					return sum, err
				}
				sum.Held = append(sum.Held, conv)
				sum.Refusals[model.ReasonHeldPolicyDisabled]++
				blocked[conv] = true
				continue
			}
		}
		ok[conv] = obs
	}

	// Pass 1: the job's stored tasks, by their stored identities. Nothing is recut and no raw
	// slice is read: a committed window replays from durable state alone.
	works, err := d.st.ListJobWork(ctx, d.c.Auth, job.ID)
	if err != nil {
		return sum, err
	}
	var queued []windowTask
	handled := map[string]bool{}
	seen := map[string]bool{}
	see := func(k string) {
		if !seen[k] {
			seen[k] = true
			sum.Windows++
		}
	}
	for _, w := range works {
		see(w.WorkKey)
		if planOnly {
			handled[w.WorkKey] = true
			continue
		}
		if blocked[w.ConversationID] {
			handled[w.WorkKey] = true
			continue
		}
		stop, err := d.gate(ctx, js, &sum)
		if stop {
			return sum, err
		}
		if d.c.Concurrency > 1 {
			queued = append(queued, windowTask{we: model.WorkEpoch{WorkKey: w.WorkKey, Epoch: w.CurrentEpoch}, conversation: w.ConversationID, ordinal: w.Ordinal, run: run})
			handled[w.WorkKey] = true
			continue
		}
		done, err := d.window(ctx, job.ID, model.WorkEpoch{WorkKey: w.WorkKey, Epoch: w.CurrentEpoch}, false, &sum)
		if err != nil {
			return sum, d.interrupted(ctx, &sum, err)
		}
		if done {
			handled[w.WorkKey] = true
		}
	}
	if !run {
		err = d.parallel(ctx, js, job.ID, queued, &sum)
		return sum, err
	}

	// Pass 2 (run only): the current source of each readable conversation. The full window plan
	// is recorded BEFORE anything is executed, so a stop leaves the rest of it countable.
	for _, conv := range scope {
		obs, readable := ok[conv]
		if !readable {
			continue
		}
		m := obs.Manifest
		wins, err := d.cut(ctx, job.Config, m)
		if err != nil {
			if ctx.Err() != nil {
				return sum, d.interrupted(ctx, &sum, err)
			}
			if model.ReasonOf(err) == "" && !errors.Is(err, model.ErrDenied) && !errors.Is(err, model.ErrDeleted) && !errors.Is(err, model.ErrNotFound) {
				return sum, err
			}
			sum.Refusals[reasonOf(err, model.ReasonRawUnavailable)]++
			continue
		}
		m.SourceDigest = m.ComputeSourceDigest()
		m.Windows = wins
		m.WindowSetDigest = model.ComputeWindowSetDigest(m.SourceDigest, job.Config.SegmentationSpec, job.Config.SegmentBytes, job.Config.WireFormat, wins)
		if err := d.st.RecordJobPlan(ctx, d.c.Auth, job.ID, conv, wins); err != nil {
			return sum, err
		}
		if _, err := d.st.RecordObserved(ctx, d.c.Auth, m, obs.Seq); err != nil && !isStaleObservation(err) {
			return sum, err
		}
		for _, w := range wins {
			stop, err := d.gate(ctx, js, &sum)
			if stop {
				return sum, err
			}
			ws := model.WorkSpec{SpaceID: job.SpaceID, Principal: d.c.Auth.Principal, ConversationID: conv, WindowKey: w.Key, ConfigID: job.ConfigID, Ordinal: w.Ordinal}
			ws.WorkKey = model.WorkKey(ws.SpaceID, ws.Principal, ws.ConversationID, ws.WindowKey, ws.ConfigID)
			rec, _, err := d.st.EnsureWork(ctx, d.c.Auth, job.ID, ws)
			if err != nil {
				return sum, err
			}
			see(rec.WorkKey)
			if planOnly {
				continue
			}
			if handled[rec.WorkKey] {
				continue
			}
			if d.c.Concurrency > 1 {
				queued = append(queued, windowTask{we: model.WorkEpoch{WorkKey: rec.WorkKey, Epoch: rec.CurrentEpoch}, conversation: conv, ordinal: rec.Ordinal, run: true})
				continue
			}
			if _, err := d.window(ctx, job.ID, model.WorkEpoch{WorkKey: rec.WorkKey, Epoch: rec.CurrentEpoch}, true, &sum); err != nil {
				return sum, d.interrupted(ctx, &sum, err)
			}
		}
	}
	err = d.parallel(ctx, js, job.ID, queued, &sum)
	return sum, err
}

// installedUnderOtherSource: some window of this conversation was installed (under any job or
// config) from a source that is not the current one. Replacing an installation is not enabled
// (held_policy_disabled), so such a conversation is never admitted again.
func installedUnderOtherSource(installed []string, digest string) bool {
	for _, d := range installed {
		if d != digest {
			return true
		}
	}
	return false
}

// gate stops the run on cancellation or on the loss of the job lease.
func (d *Driver) gate(ctx context.Context, js *JobSession, sum *JobSummary) (bool, error) {
	if err := ctx.Err(); err != nil {
		sum.Interrupt = true
		return true, err
	}
	if js != nil && js.Lost() {
		sum.LeaseLost = true
		sum.Refusals[model.ReasonLeaseLost]++
		return true, nil // clean stop: the rest of the plan stays holes
	}
	return false, nil
}

func (d *Driver) interrupted(ctx context.Context, sum *JobSummary, err error) error {
	if ctx.Err() != nil {
		sum.Interrupt = true
	}
	return err
}

// note stores the reason of a refusal with its window, on a context that survives cancellation.
func (d *Driver) note(ctx context.Context, we model.WorkEpoch, r model.ReasonCode) error {
	if r == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultBound)
	defer cancel()
	err := d.st.RecordWindowReason(cctx, d.c.Auth, we, r)
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	return err
}

func isStaleObservation(err error) bool {
	var se *model.StaleError
	return errors.As(err, &se)
}

// window routes one window by its durable state and reports whether it had durable state
// (false: it was never dispatched). A per-window refusal is counted, its reason stored with
// the window, and the next window continues; a preflight refusal (config/unsupported) or a
// cancelled context aborts.
func (d *Driver) window(ctx context.Context, jobID string, we model.WorkEpoch, run bool, sum *JobSummary) (bool, error) {
	o, durable, err := d.generateWindow(ctx, jobID, we, run, sum)
	if model.ReasonOf(err) == model.ReasonBudgetExhausted && ctx.Err() == nil {
		sum.Refusals[model.ReasonBudgetExhausted]++
		return durable, d.note(ctx, we, model.ReasonBudgetExhausted)
	}
	if err != nil {
		return durable, err
	}
	return d.applyWindow(ctx, jobID, we, o, durable, sum)
}

func (d *Driver) generateWindow(ctx context.Context, jobID string, we model.WorkEpoch, run bool, sum *JobSummary) (model.WindowOutcome, bool, error) {
	o, err := d.st.LoadOutcome(ctx, d.c.Auth, we)
	if err != nil {
		return model.WindowOutcome{}, false, err
	}
	durable := o.Class != model.OutcomeNone
	switch o.Class {
	case model.OutcomeNone, model.OutcomeInFlight, model.OutcomeSelected, model.OutcomeUnknown:
		var res RunResult
		retried := false
		switch {
		case o.Class == model.OutcomeUnknown:
			if !d.c.RetryUnknownTransportOnce {
				return model.WindowOutcome{}, true, nil
			}
			res, err = d.ex.retryUnknownTransport(ctx, jobID, we)
			retried = true
		case o.Class == model.OutcomeNone && !run:
			return model.WindowOutcome{}, false, nil // never dispatched, no live dispatch here: stays a hole
		case o.Class == model.OutcomeNone:
			sum.Dispatch++
			res, err = d.ex.RunWindow(ctx, jobID, we)
		default:
			res, err = d.ex.Resume(ctx, jobID, we)
		}
		for {
			if res.Pending != nil {
				// A measured result that is not yet accounted: finalize it (bounded, survives a
				// cancelled ctx) before anything else; never regenerate, never release the reserve.
				fres, ferr := d.ex.Finalize(ctx, *res.Pending)
				switch {
				case ferr != nil:
					sum.Refusals[reasonOf(ferr, fres.Reason)]++
					return model.WindowOutcome{}, durable, d.fold(ctx, we, reasonOf(ferr, fres.Reason), ctx.Err())
				case fres.Pending != nil:
					sum.Unconfirmed++
					return model.WindowOutcome{}, true, d.fold(ctx, we, model.ReasonFinalizeUnconfirmed, ctx.Err())
				}
				if ctx.Err() != nil {
					return model.WindowOutcome{}, true, ctx.Err()
				}
				res, err = fres, nil
				if fres.Disposition != DispDone {
					res, err = d.ex.Resume(ctx, jobID, we) // accounted: publish and map from durable state
				}
			}
			if err != nil {
				if ctx.Err() != nil || fatalForJob(err) {
					return model.WindowOutcome{}, durable, err
				}
				if model.ReasonOf(err) == model.ReasonBudgetExhausted {
					return model.WindowOutcome{}, durable, err // coordinator waits for active reserves
				}
				r := reasonOf(err, res.Reason)
				sum.Refusals[r]++
				return model.WindowOutcome{}, durable, d.note(ctx, we, r)
			}
			if res.Outcome.Class == model.OutcomeUnknown && d.c.RetryUnknownTransportOnce && !retried {
				res, err = d.ex.retryUnknownTransport(ctx, jobID, we)
				retried = true
				continue
			}
			if res.Disposition != DispDone {
				r := res.Reason
				if r == "" && res.Disposition == DispBusy {
					r = model.ReasonClaimHeld
				}
				if r != "" {
					sum.Refusals[r]++
				}
				return model.WindowOutcome{}, durable, d.note(ctx, we, r)
			}
			o = res.Outcome
			break
		}
	}
	return o, true, nil
}

func (d *Driver) applyWindow(ctx context.Context, jobID string, we model.WorkEpoch, o model.WindowOutcome, durable bool, sum *JobSummary) (bool, error) {
	switch o.Class {
	case model.OutcomeMapped, model.OutcomePartial, model.OutcomeEmpty, model.OutcomeStale:
		res, err := d.ex.ApplyWindow(ctx, jobID, we)
		if err != nil {
			if ctx.Err() != nil || fatalForJob(err) {
				return true, err
			}
			r := reasonOf(err, res.Reason)
			sum.Refusals[r]++
			return true, d.note(ctx, we, r)
		}
		if res.Disposition == ApplyDone {
			sum.Applied++
			return true, nil
		}
		r := res.Reason
		if r == "" {
			r = model.ReasonCode(res.Disposition)
		}
		sum.Refusals[r]++
		return true, d.note(ctx, we, r)
	}
	return durable, nil
}

// fold stores the reason and keeps a pending cancellation error.
func (d *Driver) fold(ctx context.Context, we model.WorkEpoch, r model.ReasonCode, cancelled error) error {
	if err := d.note(ctx, we, r); err != nil {
		return err
	}
	return cancelled
}

// fatalForJob: refusals that would repeat for every window (a pinned input differs, the mode is
// unsupported) abort the run before more windows are touched.
func fatalForJob(err error) bool {
	switch model.ReasonOf(err) {
	case model.ReasonConfigMismatch, model.ReasonUnsupportedMode:
		return true
	}
	return false
}

func reasonOf(err error, r model.ReasonCode) model.ReasonCode {
	if x := model.ReasonOf(err); x != "" {
		return x
	}
	if r != "" {
		return r
	}
	return "error"
}

// cut recomputes the window set of a manifest exactly like Executor.buildWindow.
func (d *Driver) cut(ctx context.Context, cfg model.ExtractionConfig, m model.SourceManifest) ([]model.WindowRef, error) {
	events := map[string]model.ManifestEvent{}
	for _, ev := range m.Path {
		events[ev.EventID] = ev
	}
	var parts []segment.Part
	err := storage.WithSliceReader(ctx, d.st, d.c.Auth, func(read storage.SliceReader) error {
		for _, p := range m.Parts {
			ev := events[p.EventID]
			text, err := read(model.WindowSlice{EventID: p.EventID, Role: ev.Role, EventRevision: p.Revision, PartIndex: p.PartIndex, End: p.TextBytes, PartSHA256: p.TextSHA256})
			if err != nil {
				return err
			}
			parts = append(parts, segment.Part{EventID: p.EventID, Revision: p.Revision, PartIndex: p.PartIndex, Role: ev.Role, Speaker: ev.Speaker, Time: model.WireEventTime(ev.OccurredAt, ev.SourceTime), Text: text})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res, err := segment.Build(m.ContextID, parts, cfg.SegmentBytes)
	if err != nil {
		return nil, fmt.Errorf("morpheus: segmentation failed: %w", model.ErrInvalid)
	}
	var wins []model.WindowRef
	for i, sg := range res.Segments {
		w := model.WindowRef{Ordinal: i + 1, WireSHA256: sha(sg.Wire), WireBytes: len(sg.Wire)}
		for _, ev := range sg.Events {
			mp := m.Parts[ev.PartPos]
			me := events[mp.EventID]
			w.Slices = append(w.Slices, model.WindowSlice{Alias: ev.Alias, EventID: mp.EventID, Role: me.Role, EventRevision: mp.Revision, PartIndex: mp.PartIndex,
				Start: ev.Start, End: ev.End, Sliced: ev.Sliced, PartSHA256: mp.TextSHA256, OccurredAt: me.OccurredAt, SourceTime: me.SourceTime, Zone: me.Zone})
		}
		w.Key = model.ComputeWindowKey(model.WindowKeyInput{SegmentationSpec: cfg.SegmentationSpec, SegmentBytes: cfg.SegmentBytes, WireFormat: cfg.WireFormat,
			ConversationID: m.ConversationID, ContextID: m.ContextID, WireSHA256: w.WireSHA256, Slices: w.KeySlices()})
		wins = append(wins, w)
	}
	return wins, nil
}
