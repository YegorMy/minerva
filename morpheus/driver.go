package morpheus

// RFC-014 P2.4a: the Driver walks a job's scope sequentially (concurrency 1): source catch-up,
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

	"aluna/minerva/extraction/segment"
	"aluna/minerva/model"
	"aluna/minerva/storage"
)

// DriverStore is the set of storage seams the Driver really uses.
type DriverStore interface {
	Store
	storage.ApplyStore
	storage.SourceObserver
	CreateJob(ctx context.Context, auth model.Auth, spec model.JobSpec) (model.JobRecord, error)
	EnsureWork(ctx context.Context, auth model.Auth, jobID string, w model.WorkSpec) (model.WorkRecord, bool, error)
}

// DriverConfig configures a Driver. Spec is nil on resume (the pins come from the stored job).
type DriverConfig struct {
	Auth        model.Auth
	Space       string
	JobID       string // "" with Spec: create a new job
	Scope       []string
	Spec        *model.JobSpec
	Concurrency int // only 1 is supported
	Timeout     time.Duration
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
	if c.Concurrency != 1 {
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
func (d *Driver) Run(ctx context.Context) (JobSummary, error) { return d.drive(ctx, true) }

// Resume finishes an existing job from its pins: no window is dispatched fresh, durable
// outputs are never regenerated, a window that was never dispatched stays a hole.
func (d *Driver) Resume(ctx context.Context) (JobSummary, error) { return d.drive(ctx, false) }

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

func (d *Driver) drive(ctx context.Context, run bool) (JobSummary, error) {
	job, created, err := d.job(ctx, run)
	sum := JobSummary{JobID: job.ID, Created: created, Refusals: map[model.ReasonCode]int{}}
	if err != nil {
		return sum, err
	}
	scope := append([]string(nil), job.Scope...)
	sort.Strings(scope)
	// Catch-up (metadata only, no bodies): a scope conversation whose scan status is not ok is
	// recorded as a skip and never dispatched; the authoritative read below decides the rest.
	scan, err := d.st.ScanProbes(ctx, d.c.Auth, job.SpaceID, model.ProbeScanLimits{})
	if err != nil {
		return sum, err
	}
	if _, err := d.st.DiffProbes(ctx, d.c.Auth, job.SpaceID, scan); err != nil {
		return sum, err
	}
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
			continue
		}
		wins, err := d.cut(ctx, job.Config, obs.Manifest)
		if err != nil {
			return sum, err
		}
		for _, w := range wins {
			if err := ctx.Err(); err != nil {
				sum.Interrupt = true
				return sum, err
			}
			ws := model.WorkSpec{SpaceID: job.SpaceID, Principal: d.c.Auth.Principal, ConversationID: conv, WindowKey: w.Key, ConfigID: job.ConfigID, Ordinal: w.Ordinal}
			ws.WorkKey = model.WorkKey(ws.SpaceID, ws.Principal, ws.ConversationID, ws.WindowKey, ws.ConfigID)
			rec, _, err := d.st.EnsureWork(ctx, d.c.Auth, job.ID, ws)
			if err != nil {
				return sum, err
			}
			sum.Windows++
			if err := d.window(ctx, job.ID, model.WorkEpoch{WorkKey: rec.WorkKey, Epoch: rec.CurrentEpoch}, run, &sum); err != nil {
				if ctx.Err() != nil {
					sum.Interrupt = true
				}
				return sum, err
			}
		}
	}
	return sum, nil
}

func isStaleObservation(err error) bool {
	var se *model.StaleError
	return errors.As(err, &se)
}

// window routes one window by its durable state. A per-window refusal is counted and the next
// window continues; a preflight refusal (config/unsupported) or a cancelled context aborts.
func (d *Driver) window(ctx context.Context, jobID string, we model.WorkEpoch, run bool, sum *JobSummary) error {
	o, err := d.st.LoadOutcome(ctx, d.c.Auth, we)
	if err != nil {
		return err
	}
	switch o.Class {
	case model.OutcomeNone, model.OutcomeInFlight, model.OutcomeSelected:
		var res RunResult
		switch {
		case o.Class == model.OutcomeNone && !run:
			return nil // never dispatched, resume has no live dispatch: stays a hole
		case o.Class == model.OutcomeNone, run:
			sum.Dispatch++
			res, err = d.ex.RunWindow(ctx, jobID, we)
		default:
			res, err = d.ex.Resume(ctx, jobID, we)
		}
		if err != nil {
			if ctx.Err() != nil || fatalForJob(err) {
				return err
			}
			sum.Refusals[reasonOf(err, res.Reason)]++
			return nil
		}
		if res.Disposition != DispDone {
			return nil
		}
		o = res.Outcome
	}
	switch o.Class {
	case model.OutcomeMapped, model.OutcomePartial, model.OutcomeEmpty, model.OutcomeStale:
		res, err := d.ex.ApplyWindow(ctx, jobID, we)
		if err != nil {
			if ctx.Err() != nil || fatalForJob(err) {
				return err
			}
			sum.Refusals[reasonOf(err, res.Reason)]++
			return nil
		}
		if res.Disposition == ApplyDone {
			sum.Applied++
		}
	}
	return nil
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
	for _, p := range m.Parts {
		ev := events[p.EventID]
		text, err := d.st.ReadSlice(ctx, d.c.Auth, model.WindowSlice{EventID: p.EventID, Role: ev.Role, EventRevision: p.Revision, PartIndex: p.PartIndex, End: p.TextBytes, PartSHA256: p.TextSHA256})
		if err != nil {
			return nil, err
		}
		parts = append(parts, segment.Part{EventID: p.EventID, Revision: p.Revision, PartIndex: p.PartIndex, Role: ev.Role, Speaker: ev.Speaker, Time: model.WireTime(ev.OccurredAt), Text: text})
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
				Start: ev.Start, End: ev.End, Sliced: ev.Sliced, PartSHA256: mp.TextSHA256, OccurredAt: me.OccurredAt, Zone: me.Zone})
		}
		w.Key = model.ComputeWindowKey(model.WindowKeyInput{SegmentationSpec: cfg.SegmentationSpec, SegmentBytes: cfg.SegmentBytes, WireFormat: cfg.WireFormat,
			ConversationID: m.ConversationID, ContextID: m.ContextID, WireSHA256: w.WireSHA256, Slices: w.KeySlices()})
		wins = append(wins, w)
	}
	return wins, nil
}
