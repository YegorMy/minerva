package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed/config"
	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/attempt"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/model"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

type runReport struct {
	PlanID                     ident.SHA256
	Planned, Accepted, Written int
	States                     map[string]int
	ErrorCodes                 map[string]int
	Money                      rundb.Exposure
	Nodes                      []node
}

func (p plan) fund(db *rundb.DB, runDir string) (rundb.Allocation, error) {
	if info, e := os.Stat(p.Ledger); e != nil || !info.Mode().IsRegular() {
		return rundb.Allocation{}, model.ErrInvalid
	}
	root, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		return rundb.Allocation{}, err
	}
	funding := rundb.Funding{Source: rundb.FundingLMEOpenAI, LedgerPath: p.Ledger, TotalCapPico: 60_000_000_000_000}
	a := rundb.Allocation{Scope: p.scope(), Stage: "owner-gists", CapPico: p.cap(), CallsCap: len(p.Groups), Funding: funding, Binding: rundb.ExecBinding{CanonicalRoot: root, RunDBID: "run.db", ParentPlanID: p.ID}}
	row, err := db.EnsureStandaloneRun(rundb.RunSpec{Scope: p.scope(), Kind: "owner-gists", PlanSHA: p.ID, AllocationID: a.ID(), StageCapPico: p.cap(), CallsCap: len(p.Groups), Billing: rundb.BillingMetered, MaxAttempts: 1, Extra: string(p.ID), Funding: funding})
	if err != nil {
		return a, err
	}
	a.Binding.InstanceID = row.InstanceID
	if _, err = rundb.SealAllocation(a, time.Now()); err != nil {
		return a, err
	}
	if err = db.BindAllocation(a); err != nil {
		return a, err
	}
	return a, rundb.VerifyAllocation(p.Ledger, a)
}
func (p plan) run(ctx context.Context, runDir string, backend runner.Backend) (runReport, error) {
	rep := runReport{PlanID: p.ID, Planned: len(p.Groups), States: map[string]int{}, ErrorCodes: map[string]int{}}
	if model.RunnerProfileDigest(backend.Profile()) != model.RunnerProfileDigest(p.Profile) {
		return rep, model.ErrConflict
	}
	prices, err := readPrices(p.PriceFile)
	if err != nil {
		return rep, err
	}
	// The writer lock covers source validation and canonical notes; A is never opened.
	svc, err := minerva.Open(ctx, p.Data)
	if err != nil {
		return rep, err
	}
	defer svc.Close()
	if err = p.verify(ctx, svc); err != nil {
		return rep, err
	}
	db, err := rundb.Open(runDir)
	if err != nil {
		return rep, err
	}
	defer db.Close()
	if _, err = p.fund(db, runDir); err != nil {
		return rep, err
	}
	if err = db.Lease(p.scope(), "owner-gists", 24*time.Hour, time.Now()); err != nil {
		return rep, err
	}
	if _, err = db.RecoverRunning(time.Now()); err != nil {
		return rep, err
	}
	tasks := make([]rundb.TaskSpec, 0, len(p.Groups))
	for _, g := range p.Groups {
		tasks = append(tasks, rundb.TaskSpec{TaskID: g.ID, Kind: "gist", Scope: p.scope(), QID: g.ID, RequestSHA: ident.SHA256(g.Fingerprint), State: rundb.StateUnrun})
	}
	if err = db.AddTasks(tasks); err != nil {
		return rep, err
	}
	var runErr error
	for start := 0; start < len(p.Groups) && ctx.Err() == nil; start += 16 {
		beforeCalls, e := db.Calls(p.scope())
		if e != nil {
			return rep, e
		}
		end := min(start+16, len(p.Groups))
		errs := make([]error, end-start)
		var wg sync.WaitGroup
		for i := start; i < end; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				g := p.Groups[i]
				errs[i-start] = attempt.RunTask(ctx, db, backend, attempt.Task{TaskID: g.ID, RunnerFP: g.Fingerprint, ReservePico: p.Reserve, Request: g.request()}, attempt.Options{Timeout: 600 * time.Second, Classify: func(_ rundb.Admission, res runner.Result, runErr error) rundb.FinishIn {
					in := rundb.FinishIn{Status: string(rundb.StateUnknown), ErrorCode: string(res.ErrorCode)}
					if runErr != nil {
						in.Status = string(rundb.StateFailed)
						in.CostKnown = true
						return in
					}
					if res.Status == runner.StatusUnknown {
						return in
					}
					basis := res.Usage.Billing
					freeBasis := basis == nil || (basis.Validate() == nil && basis.Certainty == runner.BillingFreeProven && basis.Evidence == runner.EvidenceNoRequest)
					if freeBasis && (res.Status == runner.StatusCancelled || res.Status == runner.StatusFailed) && res.Usage.ProviderRequests != nil && *res.Usage.ProviderRequests == 0 {
						in.Status = rundb.StatusCancelled
						in.CostKnown = true
						return in
					}
					in.CostPico, in.CostKnown = prices.Cost(p.Profile, res.Usage)
					in.Status = string(rundb.StateFailed)
					if res.Status == runner.StatusOK {
						// Preserve every schema-valid model response before support validation.
						in.OutputJSON = string(res.Payload)
						in.OutputSHA = ident.HashBytes(res.Payload)
						if _, err := g.write(res.Payload); err == nil {
							in.Status = string(rundb.StateAccepted)
							in.ErrorCode = ""
						} else {
							in.Status = string(rundb.StateProtocolError)
							in.ErrorCode = supportCode(err)
						}
					}
					return in
				}})
			}(i)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil && runErr == nil {
				runErr = e
			}
		}
		if runErr != nil {
			break
		}
		rows, e := db.Tasks(p.scope())
		if e != nil {
			return rep, e
		}
		batch := map[string]bool{}
		for _, g := range p.Groups[start:end] {
			batch[g.ID] = true
		}
		blocked := false
		for _, row := range rows {
			if batch[row.TaskID] && row.State == rundb.StateBudgetBlocked {
				blocked = true
			}
		}
		if blocked {
			afterCalls, e := db.Calls(p.scope())
			if e != nil {
				return rep, e
			}
			if afterCalls > beforeCalls && ctx.Err() == nil {
				start -= 16
				continue
			} // retry admission after settlement, not a paid attempt
			break // no progress with no active calls: genuine exhausted cap
		}
	}
	// Output was made durable in run.db before Remember. Replays never regenerate
	// accepted payloads and RequestID makes the canonical write idempotent.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	rep, err = p.applyAccepted(finishCtx, runDir, db, svc)
	if err != nil {
		return rep, err
	}
	if runErr != nil {
		return rep, runErr
	}
	if ctx.Err() != nil {
		return rep, ctx.Err()
	}
	if rep.Written != rep.Planned {
		return rep, model.ErrConflict
	}
	return rep, nil
}
func (p plan) verify(ctx context.Context, svc *minerva.Service) error {
	seen := map[model.SpanRef]bool{}
	for _, g := range p.Groups {
		for _, f := range g.Facts {
			v, err := svc.OpenMemory(ctx, auth, f.Ref)
			if err != nil || v.Belief == nil || v.Head != f.Ref.Revision || v.Freshness != model.FreshnessCurrent || v.Belief.Statement != f.Statement {
				return model.ErrConflict
			}
		}
		var input struct {
			Windows []model.WireConversation `json:"windows"`
		}
		if json.Unmarshal([]byte(g.Input), &input) != nil {
			return model.ErrInvalid
		}
		text := map[string]string{}
		for _, window := range input.Windows {
			for _, ev := range window.Events {
				text[ev.EventID] = ev.Text
			}
		}
		for _, sl := range g.Slices {
			ref := model.SpanRef{EventID: sl.EventID, Revision: sl.EventRevision, PartIndex: sl.PartIndex, Start: sl.Start, End: sl.End, PartSHA256: sl.PartSHA256}
			if seen[ref] {
				continue
			}
			seen[ref] = true
			q, err := svc.OpenSpan(ctx, auth, ref)
			if err != nil || q.Text != text[sl.Alias] {
				return model.ErrConflict
			}
		}
	}
	return nil
}
func (p plan) applyAccepted(ctx context.Context, runDir string, db *rundb.DB, svc *minerva.Service) (runReport, error) {
	rep := runReport{PlanID: p.ID, Planned: len(p.Groups), States: map[string]int{}, ErrorCodes: map[string]int{}}
	rows, err := db.Tasks(p.scope())
	if err != nil {
		return rep, err
	}
	groups := map[string]group{}
	orders := map[string]int{}
	for i, g := range p.Groups {
		orders[g.ID] = i + 1
		if g.Order > 0 {
			orders[g.ID] = g.Order
		}
		groups[g.ID] = g
	}
	var applyErr error
	for _, row := range rows {
		rep.States[string(row.State)]++
		if row.State != rundb.StateAccepted {
			attempts, e := db.Attempts(row.TaskID)
			if e != nil {
				return rep, e
			}
			for _, at := range attempts {
				if at.ErrorCode != "" {
					rep.ErrorCodes[at.ErrorCode]++
				}
			}
		}
		if row.State != rundb.StateAccepted {
			continue
		}
		rep.Accepted++
		g, ok := groups[row.TaskID]
		if !ok {
			return rep, model.ErrConflict
		}
		attempts, err := db.Attempts(row.TaskID)
		if err != nil {
			return rep, err
		}
		for _, at := range attempts {
			if at.ID != row.SelectedAttemptID {
				continue
			}
			w, err := g.write([]byte(at.OutputJSON))
			if err != nil {
				return rep, err
			}
			// Recheck head/freshness before each canonical write after model latency.
			for _, ref := range w.Premises {
				v, e := svc.OpenMemory(ctx, auth, ref)
				if e != nil || v.Belief == nil || v.Head != ref.Revision || v.Freshness != model.FreshnessCurrent {
					err = model.ErrConflict
					break
				}
			}
			if err != nil {
				applyErr = err
				continue
			}
			w.RequestID = p.scope() + ":" + g.ID
			receipt, err := svc.Remember(ctx, auth, w)
			if err != nil {
				applyErr = err
				continue
			}
			n := node{Ref: receipt.Ref, GroupID: g.ID, Order: orders[g.ID], Conversation: g.Conversation, Context: g.Context, SourceFrom: g.From, SourceTo: g.To, Windows: g.Works, Premises: w.Premises}
			for _, e := range w.Evidence {
				n.Evidence = append(n.Evidence, *e.Span)
			}
			rep.Nodes = append(rep.Nodes, n)
			rep.Written++
		}
	}
	rep.Money, err = db.Exposure(p.scope())
	if err != nil {
		return rep, err
	}
	if err = replaceJSON(filepath.Join(runDir, "REPORT.json"), rep); err != nil {
		return rep, err
	}
	return rep, applyErr
}
func (p plan) settle(ctx context.Context, runDir string) (rundb.SettleResult, error) {
	db, err := rundb.Open(runDir)
	if err != nil {
		return rundb.SettleResult{}, err
	}
	defer db.Close()
	if err = db.Lease(p.scope(), "owner-gists", 24*time.Hour, time.Now()); err != nil {
		return rundb.SettleResult{}, err
	}
	if _, err = db.RecoverRunning(time.Now()); err != nil {
		return rundb.SettleResult{}, err
	}
	result, err := db.Settle(p.scope(), time.Now())
	if err != nil {
		return result, err
	}
	// Scope closure prevents further admission before the aggregate append.
	b, _ := json.Marshal(result.Exposure)
	hash := string(ident.HashBytes(b))
	if err = rundb.SettleAllocation(result, result.Funding, hash, time.Now()); err != nil {
		return result, err
	}
	return result, replaceJSON(filepath.Join(runDir, "SETTLEMENT.json"), result)
}
func (p plan) index(ctx context.Context, path string) (any, error) {
	settings, err := config.Read(path)
	if err != nil {
		return nil, err
	}
	if settings.Hosted() {
		return nil, model.ErrDenied
	}
	embedder, err := config.New(settings, config.Options{})
	if err != nil {
		return nil, err
	}
	svc, err := minerva.Open(ctx, p.Data, minerva.WithEmbedder(embedder))
	if err != nil {
		return nil, err
	}
	defer svc.Close()
	current, err := svc.ActiveBeliefGeneration(ctx, auth, "owner", model.GenerationBeliefVector)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return nil, err
	}
	g, err := svc.BuildBeliefIndex(ctx, auth, model.BuildRequest{SpaceID: "owner", Kind: model.GenerationBeliefVector, ExpectedActive: current.ID})
	if err != nil {
		return nil, err
	}
	return map[string]any{"generation": g.ID, "documents": g.Documents, "vectors": g.Vectors, "kind": "mixed_belief_vector_including_gists"}, nil
}
func replaceJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".gists-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(append(b, '\n')); err == nil {
		err = f.Sync()
	}
	e := f.Close()
	if err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return artifact.SyncDir(filepath.Dir(path))
}
func liveBackend(p plan) (runner.Backend, error) {
	settings, _, err := readProfile(p.RunnerFile)
	if err != nil {
		return nil, err
	}
	return runnerconfig.New(settings, runnerconfig.Options{AllowHosted: true})
}
