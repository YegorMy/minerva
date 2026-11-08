package pilotrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

type judgeItem struct {
	Key    pilot.CellKey
	Blind  string
	Prompt string
	Req    pilot.JudgeRequest
}

func (e *Env) judgeDir() string { return filepath.Join(e.RunRoot, "judge") }

func (e *Env) judgeMapPath() string { return filepath.Join(e.RunRoot, "private", "judge-map.json") }

func (e *Env) judgeLimit() int { return e.M.Judge.MaxAttempts }

// judgeItems builds the blinded request of every expected key with an accepted answer. The
// gold, type and abstention come from the private map by code only.
func (e *Env) judgeItems(rows []AnswerRow) ([]judgeItem, map[pilot.CellKey]judgeItem, error) {
	all := map[pilot.CellKey]judgeItem{}
	var items []judgeItem
	for _, r := range rows {
		pi, ok := e.Private[r.Key.Case]
		if !ok {
			return nil, nil, fmt.Errorf("case %s has no private row", r.Key.Case)
		}
		pid, err := pilot.JudgePromptID(pi.Type, pi.Abstention)
		if err != nil {
			return nil, nil, err
		}
		it := judgeItem{Key: r.Key, Blind: BlindID(e.BlindSeed, r.Key), Prompt: pid}
		if r.State == pilot.StateOk {
			it.Req = pilot.JudgeRequest{BlindID: it.Blind, PromptID: pid, Question: e.CaseIn[r.Key.Case].Question.Question, Gold: pi.Gold, Hypothesis: r.Hypothesis()}
			items = append(items, it)
		}
		all[r.Key] = it
	}
	return items, all, nil
}

// RunJudge judges every accepted answer with Haiku through the durable journal. Completeness of
// the answers is checked first (exact expected set); non-ok answers are never judged and stay
// visible as unrun judgments.
func (e *Env) RunJudge(ctx context.Context) (RunReport, error) {
	rows, _, err := e.AnswerRows()
	if err != nil {
		return RunReport{}, err
	}
	keys, err := e.Keys()
	if err != nil {
		return RunReport{}, err
	}
	prs := make([]pilot.Row, len(rows))
	for i, r := range rows {
		prs[i] = pilot.Row{Key: r.Key, State: r.State}
	}
	if _, err := pilot.CheckCompleteness(keys, prs); err != nil {
		return RunReport{}, err
	}
	items, all, err := e.judgeItems(rows)
	if err != nil {
		return RunReport{}, err
	}
	// Evaluator-private owner map blind id -> row key.
	m := map[string]string{}
	for k, it := range all {
		m[it.Blind] = k.String()
	}
	mb, _ := json.MarshalIndent(m, "", " ")
	if old, err := os.ReadFile(e.judgeMapPath()); err == nil {
		var prev map[string]string
		if json.Unmarshal(old, &prev) != nil || len(prev) != len(m) {
			return RunReport{}, fmt.Errorf("judge map differs from the stored owner map")
		}
		for k, v := range m {
			if prev[k] != v {
				return RunReport{}, fmt.Errorf("judge map differs from the stored owner map")
			}
		}
	} else if err := writeReplace(e.judgeMapPath(), mb); err != nil {
		return RunReport{}, err
	}
	prof, err := e.profile(e.M.Judge.ProfileID)
	if err != nil {
		return RunReport{}, err
	}
	calls := e.M.Judge.MaxCalls
	if e.Dev {
		calls = pilot.JudgeMaxCallsDev
	}
	ex := &Exec{Stage: e.stageJudge(), RunID: e.runID("judge"), Dir: e.judgeDir(), Backend: e.Backends[prof.ID], Ledger: e.Ledger,
		Workers: e.M.Judge.Concurrency, Timeout: time.Duration(e.M.Retry.TimeoutSeconds) * time.Second, Provider: "anthropic", Model: prof.Model, MaxCalls: calls}
	var tasks []CallTask
	byTask := map[string]pilot.CellKey{}
	for _, it := range items {
		req, ident, err := JudgeCallRequest(it.Req)
		if err != nil {
			return RunReport{}, err
		}
		// The replay identity also binds the judge profile, its settings and the final runner
		// request, so a changed profile cannot resume under the old blind task ids.
		probe := req
		probe.AttemptID = "identity"
		fp, err := runner.Fingerprint(probe, e.Backends[prof.ID].Profile())
		if err != nil {
			return RunReport{}, err
		}
		if ident, err = artifact.HashArray("lme-judge-task/2", ident, prof.ID, prof.ProfileSHA256, fp); err != nil {
			return RunReport{}, err
		}
		tasks = append(tasks, CallTask{ID: it.Blind, Identity: ident, Req: req, Accept: JudgeAccept, MaxAttempts: e.judgeLimit()})
		byTask[it.Blind] = it.Key
	}
	j, err := OpenJournal(ex.Dir)
	if err != nil {
		return RunReport{}, err
	}
	defer j.Close()
	rep, err := ex.Run(ctx, j, tasks)
	if err != nil {
		return rep, err
	}
	var unexec []pilot.CellKey
	if rep.Stopped {
		for _, id := range rep.Unexecuted {
			unexec = append(unexec, byTask[id])
		}
	}
	return rep, e.recordStop(e.stageJudge(), unexec)
}

// JudgeRecords derives the judgment record of every expected key: ok / unparsed / failed /
// unknown / budget_stopped from the journal, unrun for an answer that was never judged because it
// is not ok. A key with a judge task but no terminal state has no record and counts as missing.
func (e *Env) JudgeRecords() ([]pilot.JudgeRecord, error) {
	rows, _, err := e.AnswerRows()
	if err != nil {
		return nil, err
	}
	_, all, err := e.judgeItems(rows)
	if err != nil {
		return nil, err
	}
	views, err := ReadTasks(e.judgeDir())
	if err != nil {
		return nil, err
	}
	var out []pilot.JudgeRecord
	for _, r := range rows {
		it := all[r.Key]
		if r.State != pilot.StateOk {
			out = append(out, pilot.JudgeRecord{Key: r.Key, State: pilot.StateUnrun, BlindID: it.Blind, PromptID: it.Prompt, AttemptLimit: e.judgeLimit()})
			continue
		}
		if rec, ok := JudgeRecordOf(r.Key, it.Blind, it.Prompt, e.judgeLimit(), views[it.Blind]); ok {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key.String() < out[j].Key.String() })
	return out, nil
}

// ---- launcher ----

// LaunchOptions select what the launcher runs. Everything resumes from durable state.
type LaunchOptions struct {
	SkipJudge bool
}

// Launch runs the stages in the pinned order: raw (retrieve, answer) first; then one lane per
// extractor model in parallel, each running A then B, a representation being retrieved and
// answered as soon as its extraction completes; then the judge. Budget stops are not errors:
// the remainder is recorded and the run continues with what can still run. It is safe to call
// again (resume): finished work is skipped through the journals.
func (e *Env) Launch(ctx context.Context, o LaunchOptions) error {
	if err := e.validateRun(); err != nil {
		return err
	}
	unlock, err := e.bindRunRoot()
	if err != nil {
		return err
	}
	defer unlock()
	for _, c := range e.cells() {
		if c.Representation == pilot.Raw {
			if err := e.cellAnswers(ctx, c); err != nil {
				return err
			}
		}
	}
	lanes := e.M.Order.Lanes
	errs := make([]error, len(lanes))
	done := make(chan struct{}, len(lanes))
	for i, ln := range lanes {
		go func() {
			defer func() { done <- struct{}{} }()
			for _, rep := range ln.Order {
				c := pilot.Cell{Representation: rep, ExtractorProfile: ln.ExtractorProfile}
				if _, err := e.ExtractCell(ctx, c); err != nil {
					errs[i] = err
					return
				}
				if err := e.cellAnswers(ctx, c); err != nil {
					errs[i] = err
					return
				}
			}
		}()
	}
	for range lanes {
		<-done
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	if o.SkipJudge {
		return nil
	}
	_, err = e.RunJudge(ctx)
	return err
}

func (e *Env) cellAnswers(ctx context.Context, c pilot.Cell) error {
	if _, _, err := e.RetrieveCell(ctx, c); err != nil {
		return err
	}
	_, err := e.AnswerCell(ctx, c)
	return err
}

// validateRun refuses to start when the environment does not match the manifest.
func (e *Env) validateRun() error {
	if err := e.M.Validate(); err != nil {
		return err
	}
	if e.Dev {
		if len(e.Cases) != 1 || e.Cases[0] != pilot.DevCaseID {
			return fmt.Errorf("dev-check runs only %s", pilot.DevCaseID)
		}
	} else if len(e.Cases) != len(e.M.PilotCases) {
		return fmt.Errorf("pilot scope differs from the manifest")
	} else {
		for i := range e.Cases {
			if e.Cases[i] != e.M.PilotCases[i] {
				return fmt.Errorf("pilot scope differs from the manifest")
			}
		}
	}
	if e.Ranker == nil || e.Ledger == nil || e.Price == nil || len(e.BlindSeed) < 16 {
		return fmt.Errorf("environment is incomplete")
	}
	if e.M.Concurrency > e.M.ModelSlots {
		return fmt.Errorf("extract concurrency exceeds the shared per-model slots")
	}
	// Every settings, backend, ledger and freeze check completes here, before the first call.
	return e.admit()
}
