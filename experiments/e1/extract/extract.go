package extract

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

// Options configures Run.
type Options struct {
	ExportDir   string
	RunDir      string
	FreezePath  string
	Arm         string // "A" or "B"
	AllowHosted bool
	Concurrency int
	RunID       string // optional; default derived from freeze, export and arm
	// Backend overrides the backend built from the runner settings (tests, injected clients).
	Backend runner.Backend
	// RunnerOptions are passed to runner/config.New when Backend is nil.
	RunnerOptions runnerconfig.Options
	Now           func() time.Time
}

// Report counts what one invocation did. It never contains record text.
type Report struct {
	RunID            string
	Tasks            int
	AlreadyAccepted  int
	Exhausted        int // tasks that used all attempts without an ok
	Attempted        int
	OK               int
	Failed           int
	Unknown          int
	Cancelled        int
	ResolvedDangling int
	BudgetBlocked    bool
	NotDispatched    int
	TornTail         *artifact.TornTail
}

// ErrBudget is returned (alongside a Report) when the ledger refused a reservation.
var ErrBudget = artifact.ErrCeiling

type task struct {
	id, segmentID, replicate string
	seg                      artifact.ExportSegment
	ctx                      artifact.ExportContext
}

type engine struct {
	o       Options
	fz      *LoadedFreeze
	ex      *artifact.Export
	be      runner.Backend
	profile runner.Profile
	run     artifact.RunFile
	journal *artifact.Journal
	ledger  *artifact.Ledger
	sub     bool // subscription billing (backend kind ends in "-cli")
	now     func() time.Time
	rep     Report
	mu      sync.Mutex // guards rep
	aliases map[string]map[string]artifact.Alias
	aliasMu sync.Mutex
}

// Run executes (or resumes) an extraction run for one arm.
func Run(ctx context.Context, o Options) (*Report, error) {
	if o.Arm != "A" && o.Arm != "B" {
		return nil, errors.New("extract: arm must be A or B")
	}
	if o.Concurrency < 1 {
		o.Concurrency = 1
	}
	fz, err := LoadFreeze(o.FreezePath)
	if err != nil {
		return nil, err
	}
	ex, err := artifact.ReadExport(o.ExportDir)
	if err != nil {
		return nil, err
	}
	if ex.Manifest.InputFormat.SHA256 != FrozenInputFormatSHA256 || ex.Manifest.InputFormat.SHA256 != fz.InputFormat.SHA256 {
		return nil, errors.New("extract: export input format differs from the frozen input format")
	}
	e := &engine{o: o, fz: fz, ex: ex, now: o.Now, aliases: map[string]map[string]artifact.Alias{}}
	if e.now == nil {
		e.now = time.Now
	}
	if e.be = o.Backend; e.be == nil {
		s, err := runnerconfig.Read(fz.abs(fz.RunnerSettings.Path))
		if err != nil {
			return nil, err
		}
		ro := o.RunnerOptions
		ro.AllowHosted = o.AllowHosted
		if e.be, err = runnerconfig.New(s, ro); err != nil {
			return nil, err
		}
	}
	e.profile = e.be.Profile()
	e.sub = strings.HasSuffix(e.profile.Kind, "-cli")
	e.ledger = artifact.OpenLedger(fz.abs(fz.Budget.LedgerPath))

	// Immutable run descriptor.
	runID := o.RunID
	if runID == "" {
		h, _ := artifact.HashArray("e1-run-id/1", fz.SHA256, ex.ManifestSHA256, o.Arm)
		runID = h[:32]
	}
	want := artifact.RunFile{Schema: artifact.RunSchema, RunID: runID, FreezeSHA256: fz.SHA256, ExportManifestSHA256: ex.ManifestSHA256}
	for _, c := range ex.Manifest.Contexts {
		for _, s := range c.Segments {
			want.Schedule = append(want.Schedule, artifact.ScheduleEntry{SegmentID: s.SegmentID, Arm: o.Arm, ReplicateIDs: fz.replicates(s.SegmentID)})
		}
	}
	for _, r := range fz.Replication {
		if _, _, ok := ex.Segment(r.SegmentID); !ok {
			return nil, fmt.Errorf("extract: freeze replicates unknown segment %q", r.SegmentID)
		}
	}
	if artifact.RunExists(o.RunDir) {
		have, err := artifact.ReadRun(o.RunDir)
		if err != nil {
			return nil, err
		}
		if err := have.Matches(want); err != nil {
			return nil, err
		}
	} else {
		if _, err := os.Stat(filepath.Join(o.RunDir, artifact.JournalName)); err == nil {
			return nil, errors.New("extract: run directory has a journal but no RUN.json")
		}
		if err := artifact.WriteRun(o.RunDir, want); err != nil {
			return nil, err
		}
	}
	e.run = want
	e.rep.RunID = runID

	if e.journal, err = artifact.OpenJournal(o.RunDir); err != nil { // repairs a torn tail under the lock
		return nil, err
	}
	defer e.journal.Close()
	e.rep.TornTail = e.journal.Repaired
	st, err := artifact.ReadJournal(o.RunDir)
	if err != nil {
		return nil, err
	}
	if err := e.resolveDangling(st); err != nil {
		return nil, err
	}
	if st, err = artifact.ReadJournal(o.RunDir); err != nil {
		return nil, err
	}

	var tasks []task
	for _, c := range ex.Manifest.Contexts {
		for _, s := range c.Segments {
			for _, rep := range fz.replicates(s.SegmentID) {
				id, err := e.taskID(s, rep)
				if err != nil {
					return nil, err
				}
				tasks = append(tasks, task{id: id, segmentID: s.SegmentID, replicate: rep, seg: s, ctx: c})
			}
		}
	}
	e.rep.Tasks = len(tasks)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		firstErr error
		errOnce  sync.Once
		ch       = make(chan task)
	)
	fail := func(err error) {
		errOnce.Do(func() { firstErr = err; cancel() })
	}
	for i := 0; i < o.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range ch {
				if err := e.runTask(ctx, t, st.Tasks[t.id]); err != nil {
					if errors.Is(err, artifact.ErrCeiling) || errors.Is(err, artifact.ErrCallCap) {
						e.mu.Lock()
						e.rep.BudgetBlocked = true
						e.mu.Unlock()
					}
					fail(err)
				}
			}
		}()
	}
feed:
	for i, t := range tasks {
		select {
		case ch <- t:
		case <-ctx.Done():
			e.mu.Lock()
			e.rep.NotDispatched += len(tasks) - i
			e.mu.Unlock()
			break feed
		}
	}
	close(ch)
	wg.Wait()
	rep := e.rep
	if firstErr != nil {
		return &rep, firstErr
	}
	return &rep, ctx.Err()
}

func (e *engine) taskID(s artifact.ExportSegment, replicate string) (string, error) {
	sys := e.fz.Instructions(e.o.Arm)
	return artifact.TaskID(artifact.TaskIDParts{
		RunID: e.run.RunID, FreezeSHA256: e.fz.SHA256, SnapshotID: e.ex.Manifest.SnapshotID,
		SourceSnapshotSHA256: e.ex.Manifest.SourceSnapshotSHA256, Arm: e.o.Arm, SegmentID: s.SegmentID, ReplicateID: replicate,
		WireInputSHA256: s.WireInputSHA256, PromptSHA256: artifact.SHA256Hex([]byte(sys)),
		SchemaSHA256: artifact.SHA256Hex(e.fz.Schema), InputFormatSHA256: e.ex.Manifest.InputFormat.SHA256})
}

func (e *engine) attemptID(taskID string, n int) (string, error) {
	return artifact.HashArray("e1-attempt/1", taskID, n)
}

func (e *engine) resolveDangling(st *artifact.JournalState) error {
	for _, a := range st.Dangling() {
		f := artifact.AttemptFinished{
			AttemptID: a.AttemptID, Status: runner.StatusUnknown, ErrorCode: string(runner.CodeUnknownOutcome),
			Detail: artifact.DetailUnresolvedAfterRestart, RunnerUsage: runner.Usage{AdapterAttempts: 1, Cost: runner.Cost{Source: runner.CostUnknown}},
			Provider: e.fz.Provider(), Model: e.fz.Model(),
			Cost: unknownCost(e.fz, artifact.DetailUnresolvedAfterRestart),
		}
		if err := e.journal.AppendFinished(f); err != nil {
			return err
		}
		e.rep.ResolvedDangling++
		e.rep.Unknown++
	}
	return nil
}

func unknownCost(fz *LoadedFreeze, reason string) artifact.CostRecord {
	return artifact.CostRecord{PriceTableSHA256: fz.PriceSHA256, UnknownReason: &reason}
}

var cliUSD = regexp.MustCompile(`cli_reported_usd_equivalent=([0-9]+(?:\.[0-9]+)?)`)

func (e *engine) segmentAliases(s artifact.ExportSegment) (map[string]artifact.Alias, error) {
	e.aliasMu.Lock()
	defer e.aliasMu.Unlock()
	if m, ok := e.aliases[s.SegmentID]; ok {
		return m, nil
	}
	als, err := e.ex.Aliases(s)
	if err != nil {
		return nil, err
	}
	m := make(map[string]artifact.Alias, len(als))
	for _, a := range als {
		m[a.Alias] = a
	}
	e.aliases[s.SegmentID] = m
	return m, nil
}

// runTask runs attempts for one task until an ok, the attempt limit, a non-retryable failure
// or cancellation. It returns an error only for fatal conditions (I/O, journal, budget).
func (e *engine) runTask(ctx context.Context, t task, ts *artifact.TaskState) error {
	used := 0
	if ts != nil {
		if ts.Accepted != "" {
			e.count(func(r *Report) { r.AlreadyAccepted++ })
			return nil
		}
		used = len(ts.Started)
	}
	max := e.fz.AttemptPolicy.MaxAttemptsPerTask
	if used >= max {
		e.count(func(r *Report) { r.Exhausted++ })
		return nil
	}
	wire, err := e.ex.WireInput(t.seg)
	if err != nil {
		return err
	}
	for ; used < max; used++ {
		if ctx.Err() != nil {
			e.count(func(r *Report) { r.NotDispatched++ })
			return nil
		}
		st, retry, err := e.attempt(ctx, t, wire, used)
		if err != nil {
			return err
		}
		if st == runner.StatusOK || st == runner.StatusCancelled || !retry {
			return nil
		}
	}
	e.count(func(r *Report) { r.Exhausted++ })
	return nil
}

func (e *engine) count(f func(*Report)) {
	e.mu.Lock()
	f(&e.rep)
	e.mu.Unlock()
}

// worstCase bounds the cost of a call before dispatch: input tokens <= UTF-8 bytes of system,
// user and schema plus a framing allowance; output = max_output_tokens.
func (e *engine) worstCase(req runner.Request) (artifact.Money, error) {
	in := int64(len(req.Instructions) + len(req.Input) + len(req.Schema) + 1024)
	return e.fz.PriceTable.WorstCase(e.fz.PriceKey, in, int64(req.Limits.MaxOutputTokens))
}

func (e *engine) attempt(ctx context.Context, t task, wire []byte, n int) (runner.Status, bool, error) {
	fz := e.fz
	attemptID, err := e.attemptID(t.id, n)
	if err != nil {
		return "", false, err
	}
	maxOut := fz.Limits.MaxOutputTokens
	req := runner.Request{
		TaskID: t.id, AttemptID: attemptID, Instructions: fz.Instructions(e.o.Arm), Input: string(wire), Schema: fz.Schema,
		Labels: map[string]string{"stage": fz.Stage, "arm": e.o.Arm},
		Limits: runner.Limits{MaxInputBytes: max(runner.DefaultMaxInputBytes, len(wire)+1), MaxOutputBytes: 32 << 10, MaxOutputTokens: maxOut},
	}
	fp, err := runner.Fingerprint(req, e.profile)
	if err != nil {
		return "", false, fmt.Errorf("extract: request invalid before dispatch: %w", err)
	}
	reqSHA, _ := artifact.HashArray("e1-request/1", artifact.SHA256Hex([]byte(req.Instructions)), artifact.SHA256Hex(wire),
		artifact.SHA256Hex(fz.Schema), req.Limits.MaxInputBytes, req.Limits.MaxOutputBytes, req.Limits.MaxOutputTokens, fz.Limits.TimeoutMS)
	rid, err := artifact.ReservationID(e.run.RunID, attemptID)
	if err != nil {
		return "", false, err
	}
	res := artifact.Reservation{ReservationID: rid, Stage: fz.Stage, Provider: fz.Provider(), Model: fz.Model(), RunID: e.run.RunID, AttemptID: attemptID}
	if e.sub {
		if err := e.ledger.StartSubscriptionCall(res, fz.Budget.SubscriptionMaxCallsPerStage); err != nil {
			return "", false, err
		}
	} else {
		if res.Amount, err = e.worstCase(req); err != nil {
			return "", false, err
		}
		if err := e.ledger.Reserve(res, fz.Ceiling); err != nil {
			return "", false, err
		}
	}
	cfg := artifact.SHA256Hex(fz.Settings)
	if err := e.journal.AppendStarted(artifact.AttemptStarted{TaskID: t.id, AttemptID: attemptID, Arm: e.o.Arm, ReplicateID: t.replicate,
		SegmentID: t.segmentID, BackendProfileID: fz.BackendProfileID, ConfigSHA256: cfg, RequestSHA256: reqSHA, Fingerprint: fp,
		StartedAt: e.now().UTC().Format(time.RFC3339)}); err != nil {
		return "", false, err
	}
	e.count(func(r *Report) { r.Attempted++ })

	cctx, cancel := context.WithTimeout(ctx, time.Duration(fz.Limits.TimeoutMS)*time.Millisecond)
	start := time.Now()
	result, runErr := runner.Run(cctx, e.be, req)
	cancel()
	elapsed := time.Since(start).Milliseconds()

	fin := artifact.AttemptFinished{AttemptID: attemptID, Status: result.Status, ErrorCode: string(result.ErrorCode), RunnerUsage: result.Usage,
		Provider: fz.Provider(), Model: fz.Model(), ActualModel: result.Backend.ActualModel, ElapsedMS: elapsed}
	retry := result.ErrorCode != runner.CodeInvalidRequest && result.ErrorCode != runner.CodeUnsupported
	if runErr != nil && fin.ErrorCode == "" {
		fin.Status, fin.ErrorCode = runner.StatusFailed, string(runner.CodeInvalidRequest)
	}
	if result.Status == runner.StatusOK {
		fin.Result, err = e.publish(t, attemptID, result, wire)
		if err != nil {
			return "", false, err
		}
	}
	var breach error
	fin.Cost, breach = e.settle(rid, result)
	if err := e.journal.AppendFinished(fin); err != nil {
		return "", false, err
	}
	if breach != nil {
		return "", false, breach
	}
	e.count(func(r *Report) {
		switch fin.Status {
		case runner.StatusOK:
			r.OK++
		case runner.StatusFailed:
			r.Failed++
		case runner.StatusCancelled:
			r.Cancelled++
		default:
			r.Unknown++
		}
	})
	return fin.Status, retry, nil
}

// settle closes the ledger entry for an attempt and returns its cost record. Unknown cost
// keeps the metered reservation open; a confirmed zero provider requests releases it.
func (e *engine) settle(rid string, r runner.Result) (artifact.CostRecord, error) {
	u := r.Usage
	if e.sub {
		var eq *artifact.Money
		if m := cliUSD.FindStringSubmatch(r.Diagnostics.Detail); m != nil {
			if v, err := artifact.ParseMoney(m[1]); err == nil {
				eq = &v
			}
		}
		_ = e.ledger.FinishSubscriptionCall(rid, artifact.SubscriptionUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CLIEquivalentUSD: eq})
		return unknownCost(e.fz, "subscription_billing"), nil
	}
	if u.ProviderRequests != nil && *u.ProviderRequests == 0 {
		_ = e.ledger.Release(rid)
		z := artifact.Money(0).String()
		return artifact.CostRecord{DerivedUSD: &z, PriceTableSHA256: e.fz.PriceSHA256,
			BillableBuckets: &artifact.BillableBuckets{Tier: "standard"}}, nil
	}
	c := artifact.DeriveCost(e.fz.PriceTable, e.fz.PriceSHA256, e.fz.PriceKey, u)
	if m, ok := c.Known(); ok {
		if err := e.ledger.Settle(rid, m); errors.Is(err, artifact.ErrBoundBreach) {
			return c, err // fatal: the worst-case bound was wrong
		}
	}
	return c, nil
}

// publish admits the response and writes output, records and provenance (fsynced) before the
// terminal row can be written.
func (e *engine) publish(t task, attemptID string, r runner.Result, _ []byte) (*artifact.AttemptResult, error) {
	aliases, err := e.segmentAliases(t.seg)
	if err != nil {
		return nil, err
	}
	meta := TaskMeta{TaskID: t.id, AttemptID: attemptID, Arm: e.o.Arm, ReplicateID: t.replicate,
		SnapshotID: e.ex.Manifest.SnapshotID, ContextID: t.ctx.ContextID, SegmentID: t.segmentID}
	adm, err := Admit(r.Payload, meta, aliases, e.ex.Canonical)
	if err != nil {
		return nil, err
	}
	rb, err := artifact.EncodeRecords(adm.Records)
	if err != nil {
		return nil, err
	}
	pb, err := artifact.EncodeProvenance(adm.Provenance)
	if err != nil {
		return nil, err
	}
	dir := artifact.AttemptDir(attemptID)
	for name, b := range map[string][]byte{"output.json": r.Payload, "records.jsonl": rb, "provenance.jsonl": pb} {
		if err := artifact.WriteFileSync(filepath.Join(e.o.RunDir, filepath.FromSlash(dir), name), b); err != nil {
			return nil, err
		}
	}
	return &artifact.AttemptResult{
		OutputRef: dir + "/output.json", OutputSHA256: artifact.SHA256Hex(r.Payload),
		RecordsRef: dir + "/records.jsonl", RecordsSHA256: artifact.SHA256Hex(rb),
		ProvenanceRef: dir + "/provenance.jsonl", ProvenanceSHA256: artifact.SHA256Hex(pb),
		Admitted: len(adm.Records), Rejected: adm.Rejected, Flagged: adm.Flagged}, nil
}
