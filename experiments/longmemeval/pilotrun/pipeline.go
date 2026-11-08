package pilotrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/extract"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

// Env is everything a pilot (or dev-check) run needs, assembled by the caller from the manifest,
// the pinned settings files and the public inputs. Tests inject fakes here; the real
// constructor lives in the command.
type Env struct {
	M           pilot.Manifest
	ManifestSHA string
	Dev         bool     // dev-check mode: one pinned case, "devcheck" stage names and cap
	Cases       []string // cases in scope (pilot50, or [DevCaseID])
	RunRoot     string
	PublicRoot  string

	CaseIn  map[string]CaseInputs
	Private map[string]PrivateInfo // evaluator side; read by code only

	Backends   map[string]runner.Backend // profile id -> backend
	Settings   map[string][]byte         // profile id -> exact settings bytes (sha pinned in the manifest)
	FreezePath map[pilot.Cell]string     // per A/B cell: extract freeze file (stage must match)
	Ledger     *artifact.Ledger
	Price      *artifact.PriceTable
	PriceSHA   string
	Ranker     Ranker
	Gates      map[string]Gate // by model name; shared across stages and lanes
	BlindSeed  []byte
	Backoff    []time.Duration
	// UnitsFor builds the unit source of a case; default: ExportUnits over the case export.
	UnitsFor func(ci CaseInputs, runs map[pilot.Cell]ArmRun) UnitSource
	// Extra per-run overrides for tests.
	ExtractBackoff []time.Duration
	AllowHosted    bool
	Log            func(format string, a ...any)

	mu   sync.Mutex
	srcs map[string]UnitSource
	// verified holds the retrieval identities already proven against the live inputs this run.
	verified map[pilot.CellKey]string
}

func (e *Env) logf(f string, a ...any) {
	if e.Log != nil {
		e.Log(f, a...)
	}
}

const nanoToPico = 1000

func (e *Env) cells() []pilot.Cell { return specCells(e.M) }

func specCells(m pilot.Manifest) []pilot.Cell {
	out := make([]pilot.Cell, len(m.Cells))
	for i, c := range m.Cells {
		out[i] = c.Cell
	}
	return out
}

// Keys is the exact expected row set (cases x cells x replicate 0), derived before any call.
func (e *Env) Keys() ([]pilot.CellKey, error) {
	return pilot.ExpectedKeys(e.Cases, e.cells(), pilot.MainReplicas)
}

func cellName(c pilot.Cell) string {
	if c.Representation == pilot.Raw {
		return "raw"
	}
	return string(c.Representation) + "-" + c.ExtractorProfile
}

// Stage names in the shared ledger. Dev-check uses its own stages so the pilot stage caps are
// not consumed by it, and a single metered stage so its $3 cap is one atomic combined cap.
func (e *Env) stageExtract(profile string) string {
	if e.Dev {
		return "devcheck"
	}
	return "extract:" + profile
}
func (e *Env) stageAnswer() string {
	if e.Dev {
		return "devcheck"
	}
	return "answer"
}
func (e *Env) stageJudge() string {
	if e.Dev {
		return "devcheck-judge"
	}
	return "judge"
}

func (e *Env) stageCap(stage string) artifact.Money {
	if e.Dev {
		return artifact.Money(pilot.DevCheckCapNano) * nanoToPico
	}
	for _, s := range e.M.Budget.Stages {
		if s.Stage == stage {
			return artifact.Money(s.Cap) * nanoToPico
		}
	}
	return 0
}

func (e *Env) ceiling() artifact.Money { return artifact.Money(e.M.Budget.LedgerCeiling) * nanoToPico }

func (e *Env) runID(kind string) string {
	h, _ := artifact.HashArray("lme-run/1", e.ManifestSHA, kind, e.Dev)
	return h[:32]
}

func (e *Env) profile(id string) (pilot.ModelProfile, error) {
	for _, p := range e.M.Profiles {
		if p.ID == id {
			return p, nil
		}
	}
	return pilot.ModelProfile{}, fmt.Errorf("unknown profile %q", id)
}

func (e *Env) gate(model string) Gate {
	if g := e.Gates[model]; g != nil {
		return g
	}
	return nil
}

func (e *Env) extractDir(c pilot.Cell, caseID string) string {
	return filepath.Join(e.RunRoot, "extract", cellName(c), caseID)
}

func (e *Env) armRuns(caseID string) map[pilot.Cell]ArmRun {
	out := map[pilot.Cell]ArmRun{}
	for _, c := range e.cells() {
		if c.Representation == pilot.Raw || e.Backends[c.ExtractorProfile] == nil {
			continue
		}
		out[c] = ArmRun{RunDir: e.extractDir(c, caseID), FreezePath: e.FreezePath[c], Arm: string(c.Representation),
			Profile: e.Backends[c.ExtractorProfile].Profile()}
	}
	return out
}

func (e *Env) unitSource(ci CaseInputs) UnitSource {
	runs := e.armRuns(ci.Question.CaseID)
	if e.UnitsFor != nil {
		return e.UnitsFor(ci, runs)
	}
	ids := make([]string, len(ci.Binding.Contexts))
	for i, c := range ci.Binding.Contexts {
		ids[i] = c.ContextID
	}
	return &ExportUnits{ExportDir: filepath.Join(e.PublicRoot, filepath.FromSlash(ci.Binding.ExportPath)), ContextIDs: ids, Runs: runs,
		ExpectManifestSHA: ci.Binding.ExportManifestSHA256}
}

// cachedUnitSource memoizes the unit source of a case so one export snapshot serves every
// validation and retrieval of the run.
func (e *Env) cachedUnitSource(ci CaseInputs) UnitSource {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.srcs == nil {
		e.srcs = map[string]UnitSource{}
	}
	id := ci.Question.CaseID
	if s, ok := e.srcs[id]; ok {
		return s
	}
	s := e.unitSource(ci)
	e.srcs[id] = s
	return s
}

// ---- budget stops ----

type stopFile struct {
	Stops []pilot.BudgetStop `json:"stops"`
}

func (e *Env) stopPath() string { return filepath.Join(e.RunRoot, "state", "budget-stops.json") }

func (e *Env) loadStops() (stopFile, error) {
	var s stopFile
	b, err := os.ReadFile(e.stopPath())
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// recordStop replaces the stored stop of a stage (a resume that stops again overwrites its own
// previous remainder; a resume that completes clears it).
func (e *Env) recordStop(stage string, unexec []pilot.CellKey) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, err := e.loadStops()
	if err != nil {
		return err
	}
	kept := s.Stops[:0]
	for _, b := range s.Stops {
		if b.Stage != stage {
			kept = append(kept, b)
		}
	}
	s.Stops = kept
	if len(unexec) > 0 {
		var spent pilot.NanoUSD
		if t, err := e.Ledger.Totals(); err == nil {
			st := t.ByStage[stage]
			if c, err := st.Settled.Add(st.Open); err == nil {
				spent = pilot.NanoUSD(int64(c) / nanoToPico)
			}
		}
		sort.Slice(unexec, func(i, j int) bool { return unexec[i].String() < unexec[j].String() })
		s.Stops = append(s.Stops, pilot.BudgetStop{Stage: stage, SpentNano: spent, Unexecuted: unexec})
	}
	sort.Slice(s.Stops, func(i, j int) bool { return s.Stops[i].Stage < s.Stops[j].Stage })
	if err := os.MkdirAll(filepath.Dir(e.stopPath()), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", " ")
	return writeReplace(e.stopPath(), b)
}

func (e *Env) stoppedKeys() (map[pilot.CellKey]string, error) {
	s, err := e.loadStops()
	if err != nil {
		return nil, err
	}
	m := map[pilot.CellKey]string{}
	for _, b := range s.Stops {
		for _, k := range b.Unexecuted {
			m[k] = b.Stage
		}
	}
	return m, nil
}

// ---- extraction ----

// ExtractResult reports one lane/representation extraction pass.
type ExtractResult struct {
	Cell      pilot.Cell
	Complete  int
	Stopped   bool
	Remaining []string // case ids not completed (full remainder, never substituted)
}

// ExtractCell runs the framed extraction of one cell over all cases in scope, sequentially per
// case (the model gate and the extraction concurrency bound the parallel calls). A budget stop
// ends the cell and records the full remainder of its keys.
func (e *Env) ExtractCell(ctx context.Context, c pilot.Cell) (ExtractResult, error) {
	res := ExtractResult{Cell: c}
	prof, err := e.profile(c.ExtractorProfile)
	if err != nil {
		return res, err
	}
	stage := e.stageExtract(c.ExtractorProfile)
	for i, caseID := range e.Cases {
		ci, ok := e.CaseIn[caseID]
		if !ok {
			return res, fmt.Errorf("case %s has no inputs", caseID)
		}
		o := extract.Options{ExportDir: filepath.Join(e.PublicRoot, filepath.FromSlash(ci.Binding.ExportPath)), RunDir: e.extractDir(c, caseID),
			FreezePath: e.FreezePath[c], Arm: string(c.Representation), AllowHosted: e.AllowHosted, Concurrency: e.M.Concurrency,
			Backend: e.Backends[c.ExtractorProfile], Backoff: e.ExtractBackoff, InputWrap: WrapInput, WrapperID: WrapID(),
			StageCap: e.stageCap(stage)}
		if g := e.gate(prof.Model); g != nil {
			o.Gate = g.Acquire
		}
		if err := e.checkFreeze(c, stage); err != nil {
			return res, err
		}
		rep, err := extract.Run(ctx, o)
		if rep != nil && rep.BudgetBlocked || errors.Is(err, artifact.ErrCeiling) || errors.Is(err, artifact.ErrCallCap) {
			res.Stopped = true
			res.Remaining = append([]string(nil), e.Cases[i:]...)
			break
		}
		if err != nil {
			return res, fmt.Errorf("extract %s %s: %w", cellName(c), caseID, err)
		}
		if rep.AlreadyAccepted+rep.OK < rep.Tasks {
			// Some task is exhausted or failed non-retryably: the case stays incomplete.
			res.Remaining = append(res.Remaining, caseID)
			continue
		}
		res.Complete++
	}
	var unexec []pilot.CellKey
	for _, id := range res.Remaining {
		unexec = append(unexec, c.Key(id, 0))
	}
	if res.Stopped {
		if err := e.recordStop(stage+"/"+cellName(c), unexec); err != nil {
			return res, err
		}
	} else if err := e.recordStop(stage+"/"+cellName(c), nil); err != nil {
		return res, err
	}
	return res, nil
}

// ---- retrieval ----

// RetrievalPinsOf derives the retrieval pins from the manifest's answer settings.
func (e *Env) retrievalPins() RetrievalPins {
	a := e.M.Answer
	h, _ := artifact.HashArray("lme-ranker/1", a.EmbeddingID, a.EmbeddingSHA, a.RerankerID, a.RerankerSHA, a.ProjectionID, a.ProjectionSHA, a.TopK)
	return RetrievalPins{RankerPin: h, Budget: a.MaxPayloadBytes}
}

func (e *Env) store() RetrievalStore {
	return RetrievalStore{Dir: filepath.Join(e.RunRoot, "retrieval")}
}

// liveRecord loads the stored retrieval of a row and proves it against the live pinned inputs
// (question, unit renderings, ranker and rendering pins, packed payload): a stale, edited or
// foreign record is refused before any paid call. A missing record is (nil, nil).
func (e *Env) liveRecord(ctx context.Context, key pilot.CellKey) (*RetrievalRecord, error) {
	r, err := e.store().Load(key)
	if err != nil || r == nil {
		return nil, err
	}
	e.mu.Lock()
	ok := e.verified[key] == r.Identity
	e.mu.Unlock()
	if ok {
		return r, nil
	}
	ci := e.CaseIn[key.Case]
	_, units, ident, err := liveUnits(ctx, ci, key, e.cachedUnitSource(ci), e.retrievalPins())
	if err != nil {
		return nil, fmt.Errorf("retrieval %s: %w", key, err)
	}
	if err := r.verifyLive(units, ident); err != nil {
		return nil, fmt.Errorf("retrieval %s: stored record refused: %w", key, err)
	}
	e.mu.Lock()
	if e.verified == nil {
		e.verified = map[pilot.CellKey]string{}
	}
	e.verified[key] = r.Identity
	e.mu.Unlock()
	return r, nil
}

// RetrieveCell computes and persists the retrieval of every case of a cell. Rows whose
// extraction is incomplete are skipped (they stay unrun / budget_stopped), never filled. A record
// already stored is reused only after it is proven against the live inputs.
func (e *Env) RetrieveCell(ctx context.Context, c pilot.Cell) (done, skipped int, err error) {
	for _, caseID := range e.Cases {
		key := c.Key(caseID, 0)
		if r, lerr := e.liveRecord(ctx, key); lerr != nil {
			if errors.Is(lerr, harness.ErrIncomplete) {
				skipped++
				continue
			}
			return done, skipped, lerr
		} else if r != nil {
			done++
			continue
		}
		ci := e.CaseIn[caseID]
		rec, rerr := RetrieveCell(ctx, ci, key, e.cachedUnitSource(ci), e.Ranker, e.retrievalPins())
		if rerr != nil {
			if errors.Is(rerr, harness.ErrIncomplete) {
				skipped++
				continue
			}
			return done, skipped, fmt.Errorf("retrieve %s: %w", key, rerr)
		}
		if err := e.store().Save(rec); err != nil {
			return done, skipped, err
		}
		done++
	}
	return done, skipped, nil
}

// ---- answers ----

func (e *Env) answerDir(c pilot.Cell) string { return filepath.Join(e.RunRoot, "answers", cellName(c)) }

func (e *Env) answerExec(dir string) (*Exec, runner.Profile, pilot.ModelProfile, error) {
	prof, err := e.profile(e.M.Answer.AnswererProfile)
	if err != nil {
		return nil, runner.Profile{}, prof, err
	}
	be := e.Backends[prof.ID]
	ex := &Exec{Stage: e.stageAnswer(), RunID: e.runID("answer"), Dir: dir, Backend: be, Ledger: e.Ledger, Gate: e.gate(prof.Model),
		Workers: e.M.ModelSlots, Timeout: time.Duration(e.M.Retry.TimeoutSeconds) * time.Second, Backoff: e.Backoff, Provider: "openai", Model: prof.Model,
		Price: e.Price, PriceSHA: e.PriceSHA, PriceKey: prof.PriceKey, Ceiling: e.ceiling(), StageCap: e.stageCap(e.stageAnswer())}
	return ex, be.Profile(), prof, nil
}

// AnswerCell answers every retrieved row of a cell (r0 only) through the durable journal.
func (e *Env) AnswerCell(ctx context.Context, c pilot.Cell) (RunReport, error) {
	ex, bp, prof, err := e.answerExec(e.answerDir(c))
	if err != nil {
		return RunReport{}, err
	}
	var tasks []CallTask
	var keys []pilot.CellKey
	for _, caseID := range e.Cases {
		key := c.Key(caseID, 0)
		rr, err := e.liveRecord(ctx, key)
		if err != nil {
			return RunReport{}, err
		}
		if rr == nil {
			continue
		}
		t, err := AnswerCall(ex.RunID, e.CaseIn[caseID].Question, *rr, prof.ID, prof.ProfileSHA256, bp, e.M.Retry.MaxAttempts, false)
		if err != nil {
			return RunReport{}, err
		}
		tasks, keys = append(tasks, t), append(keys, key)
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
	if rep.Stopped {
		var unexec []pilot.CellKey
		byTask := map[string]pilot.CellKey{}
		for i, t := range tasks {
			byTask[t.ID] = keys[i]
		}
		for _, id := range rep.Unexecuted {
			unexec = append(unexec, byTask[id])
		}
		if err := e.recordStop(e.stageAnswer()+"/"+cellName(c), unexec); err != nil {
			return rep, err
		}
	} else if err := e.recordStop(e.stageAnswer()+"/"+cellName(c), nil); err != nil {
		return rep, err
	}
	return rep, nil
}

// AnswerRows derives the state of every expected key. A key never retrieved or dispatched is
// budget_stopped when a recorded stop lists it, else unrun; nothing is dropped.
func (e *Env) AnswerRows() ([]AnswerRow, map[pilot.CellKey]*RetrievalRecord, error) {
	keys, err := e.Keys()
	if err != nil {
		return nil, nil, err
	}
	stops, err := e.stoppedKeys()
	if err != nil {
		return nil, nil, err
	}
	rows := make([]AnswerRow, 0, len(keys))
	recs := map[pilot.CellKey]*RetrievalRecord{}
	views := map[pilot.Cell]map[string]*TaskView{}
	for _, k := range keys {
		cell := pilot.Cell{Representation: k.Representation, ExtractorProfile: k.ExtractorProfile}
		rr, err := e.store().Load(k)
		if err != nil {
			return nil, nil, err
		}
		recs[k] = rr
		row := AnswerRow{Key: k, State: pilot.StateUnrun}
		if rr != nil {
			if views[cell] == nil {
				if views[cell], err = ReadTasks(e.answerDir(cell)); err != nil {
					return nil, nil, err
				}
			}
			id, _ := AnswerTaskID(e.runID("answer"), k)
			am := AllowFromRecord(rr)
			row = AnswerRowOf(k, views[cell][id], am, e.M.Retry.MaxAttempts)
		}
		if _, stopped := stops[k]; stopped && row.State == pilot.StateUnrun {
			row.State = pilot.StateBudgetStopped
		}
		rows = append(rows, row)
	}
	return rows, recs, nil
}
