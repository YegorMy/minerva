package morpheus

// Batch is an explicit, restartable host workflow, never a long Generator.Run.
// Canonical captures, claims, accounting, selection and apply stay in the Store.
// The private directory holds transport requests/results and a small submit journal.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/openaicompat"
	"github.com/YegorMy/minerva/storage"
)

const batchPlanVersion = "morpheus-batch/1"

// BatchLimits bounds one shard. InputTokens is the operator's available queued
// input-token quota for this model, after other remote batches. We conservatively
// budget JSONL bytes + 512 framing tokens per request, without a tokenizer guess.
type BatchLimits struct {
	Requests    int
	FileBytes   int
	InputTokens int64
}

type batchEntry struct {
	Work        model.WorkEpoch
	Request     runner.Request
	Fingerprint string
	ReservePico int64
}

type batchPlan struct {
	Version, ID, JobID, ConfigID, PriceTableID string
	Directory                                  string
	Profile                                    runner.Profile
	Entries                                    []batchEntry
	InputSHA                                   string
	InputBytes                                 int
	InputTokens, ReservePico                   int64
}

type batchState struct {
	PlanID       string
	Admitted     bool
	InputFileID  string
	SubmitIntent bool
	Remote       *openaicompat.Batch
	Collected    bool
}

// BatchSummary contains metadata only: never source, prompts or model output.
type BatchSummary struct {
	PlanID, JobID, BatchID, Status string
	Requests, InputBytes           int
	InputTokenBound, ReservePico   int64
	Accounted, Missing, Applied    int
}

// BatchRun operates one shard directory. Like the store, it has one local operator;
// callers must not run simultaneous mutations of the same directory.
type BatchRun struct {
	ex     *Executor
	st     DriverStore
	client *openaicompat.BatchClient
	dir    string
}

func NewBatchRun(ex *Executor, st DriverStore, client *openaicompat.BatchClient, dir string) (*BatchRun, error) {
	if ex == nil || st == nil || client == nil || dir == "" || ex.gen == nil || ex.ps == nil || ex.tmpl == nil || model.RunnerProfileDigest(ex.gen.Profile()) != model.RunnerProfileDigest(client.Profile()) {
		return nil, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &BatchRun{ex, st, client, abs}, nil
}

func batchInvalid() error {
	return fmt.Errorf("morpheus: batch binding or journal mismatch: %w", model.ErrConflict)
}

func (p batchPlan) identity() string { p.ID = ""; raw, _ := json.Marshal(p); return sha(raw) }
func (p batchPlan) summary(s batchState) BatchSummary {
	v := BatchSummary{PlanID: p.ID, JobID: p.JobID, Status: "prepared", Requests: len(p.Entries), InputBytes: p.InputBytes, InputTokenBound: p.InputTokens, ReservePico: p.ReservePico}
	if s.Admitted {
		v.Status = "admitted"
	}
	if s.SubmitIntent {
		v.Status = "submit_unknown"
	}
	if s.Remote != nil {
		v.BatchID, v.Status = s.Remote.ID, s.Remote.Status
	}
	if s.Collected {
		v.Status = "collected"
	}
	return v
}

// Prepare captures the first eligible shard from Driver.Plan's stored work. It
// creates no attempt, reservation, API request or funding allocation. Repeating
// the same directory returns its immutable plan. Use a new directory for a next shard.
func (b *BatchRun) Prepare(ctx context.Context, jobID string, lim BatchLimits) (BatchSummary, error) {
	ctx = storage.WithSourceReuse(ctx) // one read and one cut per conversation for this call
	if _, err := os.Stat(filepath.Join(b.dir, "PLAN.json")); err == nil {
		p, s, err := b.load(ctx)
		if err != nil {
			return BatchSummary{}, err
		}
		if p.JobID != jobID {
			return BatchSummary{}, batchInvalid()
		}
		return p.summary(s), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return BatchSummary{}, err
	}
	if lim.Requests <= 0 || lim.Requests > openaicompat.MaxBatchRequests || lim.FileBytes <= 0 || lim.FileBytes > openaicompat.MaxBatchFileBytes || lim.InputTokens <= 0 {
		return BatchSummary{}, model.ErrInvalid
	}
	job, err := b.st.LoadJob(ctx, b.ex.auth, jobID)
	if err != nil {
		return BatchSummary{}, err
	}
	if _, err = b.ex.preflight(job); err != nil {
		return BatchSummary{}, err
	}
	if job.Budget.Mode != model.BudgetMetered {
		return BatchSummary{}, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	js, err := b.ex.StartJob(ctx, jobID)
	if err != nil {
		return BatchSummary{}, err
	}
	defer js.Close()
	totals, err := b.st.LedgerTotals(ctx, b.ex.auth, job.LedgerID)
	if err != nil {
		return BatchSummary{}, err
	}
	works, err := b.st.ListJobWork(ctx, b.ex.auth, jobID)
	if err != nil {
		return BatchSummary{}, err
	}
	sort.Slice(works, func(i, j int) bool {
		if works[i].ConversationID != works[j].ConversationID {
			return works[i].ConversationID < works[j].ConversationID
		}
		return works[i].Ordinal < works[j].Ordinal
	})
	p := batchPlan{Version: batchPlanVersion, Directory: b.dir, JobID: jobID, ConfigID: job.ConfigID, PriceTableID: job.PriceTableID, Profile: b.client.Profile()}
	var input bytes.Buffer
	limited := false // a request, byte, token or budget limit ended the selection
	for _, w := range works {
		if err := ctx.Err(); err != nil {
			return BatchSummary{}, err
		}
		we := model.WorkEpoch{WorkKey: w.WorkKey, Epoch: w.CurrentEpoch}
		jw, err := b.ex.load(ctx, jobID, we)
		if err != nil {
			return BatchSummary{}, err
		}
		if len(jw.attempts) != 0 || jw.selected != "" {
			continue
		}
		dp, err := b.ex.prepareRequest(ctx, jw, we)
		if err != nil {
			return BatchSummary{}, err
		}
		// Distinct shard directories must never replay the same dispatch claim:
		// two offline preparations may overlap before either has been admitted.
		dp.request.AttemptID = sha([]byte("morpheus-batch-attempt/1|" + b.dir + "|" + we.WorkKey + "|" + strconv.FormatInt(we.Epoch, 10)))
		line, fp, err := b.client.Encode(dp.request)
		if err != nil {
			return BatchSummary{}, batchInvalid()
		}
		tokens := int64(len(line)) + 512
		// Price the full prompt bound, including instructions/schema/framing.
		// Runner.MaxInputBytes alone bounds only Input, not those other fields.
		priced := dp.request
		if int64(priced.Limits.MaxInputBytes) < tokens {
			priced.Limits.MaxInputBytes = int(tokens)
		}
		dp.reserve, err = b.ex.ps.Reserve(p.Profile, priced)
		if err != nil || dp.reserve <= 0 {
			return BatchSummary{}, model.Reasoned(model.ErrConflict, model.ReasonBudgetUnknown)
		}
		if len(p.Entries) >= lim.Requests || len(line) > lim.FileBytes-input.Len() || tokens > lim.InputTokens-p.InputTokens {
			limited = true
			break
		}
		if why := job.Budget.Admit(totals, 0, true, dp.reserve); why != "" {
			limited = true
			break
		}
		if !dp.haveCapture {
			if _, err = b.st.CaptureWindow(ctx, b.ex.auth, jobID, dp.capture); err != nil {
				return BatchSummary{}, err
			}
		}
		p.Entries = append(p.Entries, batchEntry{we, dp.request, fp, dp.reserve})
		input.Write(line)
		p.InputTokens += tokens
		p.ReservePico += dp.reserve
		totals.OpenReservedPico += dp.reserve
	}
	if len(p.Entries) == 0 {
		if !limited {
			return BatchSummary{}, model.Reasoned(model.ErrConflict, model.ReasonNoWork) // an empty plan is not a budget problem
		}
		return BatchSummary{}, model.Reasoned(model.ErrConflict, model.ReasonBudgetExhausted)
	}
	p.InputBytes, p.InputSHA = input.Len(), sha(input.Bytes())
	p.ID = p.identity()
	if err = os.MkdirAll(b.dir, 0700); err != nil {
		return BatchSummary{}, err
	}
	if err = privateBatchFile(b.dir, "input.jsonl", input.Bytes()); err != nil {
		return BatchSummary{}, err
	}
	if err = privateBatchJSON(b.dir, "PLAN.json", p); err != nil {
		return BatchSummary{}, err
	}
	s := batchState{PlanID: p.ID}
	if err = privateBatchJSON(b.dir, "STATE.json", s); err != nil {
		return BatchSummary{}, err
	}
	return p.summary(s), nil
}

func loadBatchFiles(dir string, profile runner.Profile) (batchPlan, batchState, error) {
	var p batchPlan
	var s batchState
	raw, err := os.ReadFile(filepath.Join(dir, "PLAN.json"))
	if err != nil {
		return p, s, err
	}
	if json.Unmarshal(raw, &p) != nil || p.Version != batchPlanVersion || p.Directory != dir || p.ID != p.identity() || len(p.Entries) == 0 || model.RunnerProfileDigest(p.Profile) != model.RunnerProfileDigest(profile) {
		return p, s, batchInvalid()
	}
	raw, err = os.ReadFile(filepath.Join(dir, "STATE.json"))
	if err != nil {
		return p, s, err
	}
	if json.Unmarshal(raw, &s) != nil || s.PlanID != p.ID {
		return p, s, batchInvalid()
	}
	return p, s, nil
}

func (b *BatchRun) load(ctx context.Context) (batchPlan, batchState, error) {
	p, s, err := loadBatchFiles(b.dir, b.client.Profile())
	if err != nil {
		return p, s, err
	}
	job, err := b.st.LoadJob(ctx, b.ex.auth, p.JobID)
	if err != nil {
		return p, s, err
	}
	if job.ConfigID != p.ConfigID || job.PriceTableID != p.PriceTableID {
		return p, s, batchInvalid()
	}
	if _, err = b.ex.preflight(job); err != nil {
		return p, s, err
	}
	return p, s, nil
}

func (b *BatchRun) save(s batchState) error { return privateBatchJSON(b.dir, "STATE.json", s) }
func remoteMatches(p batchPlan, s batchState, v openaicompat.Batch) bool {
	return v.InputFileID == s.InputFileID && v.Metadata["minerva_plan"] == p.ID && v.Endpoint == openaicompat.BatchEndpoint && (s.Remote == nil || s.Remote.ID == v.ID)
}

// Submit admits the entire shard before uploading/submitting. An interrupted or
// ambiguous Create is resolved only with Find; zero/multiple matches stay held.
// There is no automatic paid retry, including after a terminal failed batch.
func (b *BatchRun) Submit(ctx context.Context) (BatchSummary, error) {
	ctx = storage.WithSourceReuse(ctx)
	p, s, err := b.load(ctx)
	if err != nil {
		return BatchSummary{}, err
	}
	if s.Remote != nil {
		return p.summary(s), nil
	}
	if s.SubmitIntent {
		matches, err := b.client.Find(ctx, s.InputFileID, p.ID)
		if err != nil {
			return p.summary(s), err
		}
		if len(matches) != 1 || !remoteMatches(p, s, matches[0]) {
			return p.summary(s), fmt.Errorf("morpheus: unresolved batch submit; reservations held: %w", model.ErrConflict)
		}
		s.Remote = &matches[0]
		err = b.save(s)
		return p.summary(s), err
	}
	input, err := os.ReadFile(filepath.Join(b.dir, "input.jsonl"))
	if err != nil {
		return p.summary(s), err
	}
	if len(input) != p.InputBytes || sha(input) != p.InputSHA {
		return p.summary(s), batchInvalid()
	}
	js, err := b.ex.StartJob(ctx, p.JobID)
	if err != nil {
		return p.summary(s), err
	}
	defer js.Close()
	for _, v := range p.Entries {
		jw, err := b.ex.load(ctx, p.JobID, v.Work)
		if err != nil {
			return p.summary(s), err
		}
		for _, a := range jw.attempts {
			if a.ID != v.Request.AttemptID {
				return p.summary(s), model.Reasoned(model.ErrConflict, model.ReasonClaimHeld)
			}
		}
		cp, err := b.st.LoadCapture(ctx, b.ex.auth, v.Work)
		if err != nil {
			return p.summary(s), err
		}
		check, err := b.st.RecheckCapture(ctx, b.ex.auth, v.Work)
		if err != nil {
			return p.summary(s), err
		}
		if !check.Current {
			return p.summary(s), model.Reasoned(model.ErrStale, check.Reason)
		}
		line, fp, err := b.client.Encode(v.Request)
		if err != nil || fp != v.Fingerprint || v.Request.Input != string(cp.Input) {
			return p.summary(s), batchInvalid()
		}
		priced := v.Request
		if bound := len(line) + 512; priced.Limits.MaxInputBytes < bound {
			priced.Limits.MaxInputBytes = bound
		}
		reserve, err := b.ex.ps.Reserve(p.Profile, priced)
		if err != nil || reserve != v.ReservePico {
			return p.summary(s), model.Reasoned(model.ErrConflict, model.ReasonBudgetUnknown)
		}
		claim, err := b.st.AdmitAndClaimFenced(ctx, b.ex.auth, js.s.fence, model.AdmitRequest{WorkEpoch: v.Work, AttemptID: v.Request.AttemptID, Fingerprint: v.Fingerprint, ReservePicoUSD: v.ReservePico, Guard: cp.Guard})
		if err != nil {
			return p.summary(s), err
		}
		if claim.Attempt.Status != "intent" && claim.Attempt.Status != "queued" {
			return p.summary(s), batchInvalid()
		}
		if err = b.st.QueueAttempt(ctx, b.ex.auth, js.s.fence, claim.Attempt.ID, claim.Token); err != nil {
			return p.summary(s), err
		}
	}
	s.Admitted = true
	if err = b.save(s); err != nil {
		return p.summary(s), err
	}
	if s.InputFileID == "" {
		s.InputFileID, err = b.client.Upload(ctx, "input.jsonl", input)
		if err != nil {
			return p.summary(s), err
		}
		if err = b.save(s); err != nil {
			return p.summary(s), err
		}
	}
	if js.Lost() {
		return p.summary(s), model.Reasoned(model.ErrConflict, model.ReasonLeaseLost)
	}
	s.SubmitIntent = true
	if err = b.save(s); err != nil {
		return p.summary(s), err
	}
	v, err := b.client.Create(ctx, s.InputFileID, p.ID)
	if err != nil {
		return p.summary(s), err
	}
	if !remoteMatches(p, s, v) {
		return p.summary(s), batchInvalid()
	}
	s.Remote = &v
	err = b.save(s)
	return p.summary(s), err
}

// PollBatch updates only the private transport journal. It opens no canonical
// store, so a host can poll while an import holds the store's writer lock.
func PollBatch(ctx context.Context, client *openaicompat.BatchClient, dir, configID, priceTableID string) (BatchSummary, error) {
	if client == nil {
		return BatchSummary{}, model.ErrInvalid
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return BatchSummary{}, err
	}
	p, s, err := loadBatchFiles(dir, client.Profile())
	if err != nil {
		return BatchSummary{}, err
	}
	if p.ConfigID != configID || p.PriceTableID != priceTableID {
		return BatchSummary{}, batchInvalid()
	}
	return pollBatch(ctx, client, dir, p, s)
}

// Poll makes one status request and returns immediately. The CLI uses PollBatch
// directly so it can run while another command holds the canonical writer.
func (b *BatchRun) Poll(ctx context.Context) (BatchSummary, error) {
	p, s, err := b.load(ctx)
	if err != nil {
		return BatchSummary{}, err
	}
	return pollBatch(ctx, b.client, b.dir, p, s)
}

func pollBatch(ctx context.Context, client *openaicompat.BatchClient, dir string, p batchPlan, s batchState) (BatchSummary, error) {
	if s.Remote == nil {
		return p.summary(s), model.ErrConflict
	}
	if s.Collected {
		return p.summary(s), nil
	}
	v, err := client.Poll(ctx, s.Remote.ID)
	if err != nil {
		return p.summary(s), err
	}
	if !remoteMatches(p, s, v) {
		return p.summary(s), batchInvalid()
	}
	s.Remote = &v
	err = privateBatchJSON(dir, "STATE.json", s)
	return p.summary(s), err
}

// Collect downloads both terminal files before applying anything. Conflicting
// duplicate/foreign IDs stop collection; missing rows settle as unknown/held.
// Explicit batch_expired rows or input validation failure prove non-execution.
func (b *BatchRun) Collect(ctx context.Context) (BatchSummary, error) {
	ctx = storage.WithSourceReuse(ctx)
	p, s, err := b.load(ctx)
	if err != nil {
		return BatchSummary{}, err
	}
	if s.Remote == nil || !s.Remote.Terminal() {
		return p.summary(s), model.ErrConflict
	}
	validationFailed := s.Remote.Status == "failed" && s.Remote.Counts.Completed == 0 && s.Remote.OutputFileID == ""
	rows := map[string][]byte{}
	known := map[string]bool{}
	for _, v := range p.Entries {
		known[v.Request.AttemptID] = true
	}
	for _, file := range []struct{ id, name string }{{s.Remote.OutputFileID, "output.jsonl"}, {s.Remote.ErrorFileID, "errors.jsonl"}} {
		// A failed validation batch never began generation. Its optional error
		// file is diagnostic, not evidence of an executed request or its cost.
		if validationFailed {
			continue
		}
		if file.id == "" {
			continue
		}
		path := filepath.Join(b.dir, file.name)
		if _, err = os.Stat(path); errors.Is(err, os.ErrNotExist) {
			if s.Collected {
				return p.summary(s), batchInvalid()
			}
			f, err := os.CreateTemp(b.dir, ".result-*")
			if err != nil {
				return p.summary(s), err
			}
			err = b.client.Download(ctx, file.id, f)
			if err == nil {
				err = f.Sync()
			}
			closeErr := f.Close()
			if err == nil {
				err = closeErr
			}
			if err == nil {
				err = os.Rename(f.Name(), path)
			}
			if err != nil {
				os.Remove(f.Name())
				return p.summary(s), err
			}
		} else if err != nil {
			return p.summary(s), err
		}
		f, err := os.Open(path)
		if err != nil {
			return p.summary(s), err
		}
		scan := bufio.NewScanner(f)
		scan.Buffer(make([]byte, 64<<10), runner.MaxOutputBytesCap+1<<20)
		for scan.Scan() {
			raw := append([]byte(nil), scan.Bytes()...)
			item, err := openaicompat.ParseBatchItem(raw)
			if err != nil || !known[item.ID] {
				f.Close()
				return p.summary(s), batchInvalid()
			}
			if old, ok := rows[item.ID]; ok && !bytes.Equal(old, raw) {
				f.Close()
				return p.summary(s), batchInvalid()
			}
			rows[item.ID] = raw
		}
		err = scan.Err()
		f.Close()
		if err != nil {
			return p.summary(s), err
		}
	}
	js, err := b.ex.StartJob(ctx, p.JobID)
	if err != nil {
		return p.summary(s), err
	}
	defer js.Close()
	sum := p.summary(s)
	for _, v := range p.Entries {
		if err = ctx.Err(); err != nil {
			return sum, err
		}
		wd, err := b.st.LoadWork(ctx, b.ex.auth, v.Work.WorkKey)
		if err != nil {
			return sum, err
		}
		var token model.ClaimToken
		var att model.AttemptRecord
		for _, ep := range wd.Epochs {
			if ep.Epoch == v.Work.Epoch {
				token = model.ClaimToken(ep.ClaimSeq)
				for _, a := range ep.Attempts {
					if a.ID == v.Request.AttemptID {
						att = a
					}
				}
			}
		}
		if att.ID == "" || att.JobID != p.JobID || att.Fingerprint != v.Fingerprint {
			return sum, batchInvalid()
		}
		if att.Status == "queued" {
			res := runner.Result{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
			if raw, ok := rows[v.Request.AttemptID]; ok {
				item, _ := openaicompat.ParseBatchItem(raw)
				res, err = b.client.Decode(ctx, v.Request, item)
				if err != nil {
					return sum, err
				}
			} else if validationFailed {
				// The provider's failed batch status means input validation failed,
				// before any generation. This is not a partial/expired result.
				zero := int64(0)
				res = runner.Result{Status: runner.StatusFailed, ErrorCode: runner.CodeInvalidRequest, Usage: runner.Usage{ProviderRequests: &zero, Billing: &runner.BillingBasis{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceNoRequest}}}
			} else {
				sum.Missing++
			}
			ar, payload := b.ex.attemptResult(p.Profile, v.Request, res, nil)
			if ar.Status == "ok" {
				_, err = b.st.AcceptAttemptResult(ctx, b.ex.auth, ar, payload, token)
			} else {
				err = b.st.FinishAttempt(ctx, b.ex.auth, ar, token)
			}
			if err != nil {
				return sum, err
			}
		}
		sum.Accounted++
		res, err := b.ex.Resume(ctx, p.JobID, v.Work)
		if err != nil {
			return sum, err
		}
		if res.Outcome.Class == model.OutcomeMapped || res.Outcome.Class == model.OutcomePartial || res.Outcome.Class == model.OutcomeEmpty || res.Outcome.Class == model.OutcomeAllRejected {
			applied, applyErr := b.ex.ApplyWindow(ctx, p.JobID, v.Work)
			if applyErr != nil {
				return sum, applyErr
			}
			if applied.Disposition == ApplyDone {
				sum.Applied++
			}
		}
	}
	s.Collected = true
	if err = b.save(s); err != nil {
		return sum, err
	}
	sum.Status = "collected"
	return sum, nil
}

func privateBatchJSON(dir, name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return privateBatchFile(dir, name, append(raw, '\n'))
}
func privateBatchFile(dir, name string, raw []byte) error {
	f, err := os.CreateTemp(dir, ".batch-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
