package devrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armdb"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/store"
	lme "aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/agent"
	"aluna/minerva/experiments/longmemeval/static"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/report"
	"aluna/minerva/runner"
)

const (
	agentRawCell     = agent.Raw
	agentDrillCell   = agent.Drill
	agentDecisions   = 6
	agentResultBytes = 16384
)

func resolvePath(base, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(base), path)
	}
	path, _ = filepath.Abs(path)
	return path
}

// loadFollowup binds a new answer-only phase to a completed parent. Original Config
// fields stay unchanged for base runs; optional follow-up fields never enter their IDs.
func loadFollowup(path string, c Config) (*Plan, error) {
	parentPath := resolvePath(path, c.ParentConfig)
	var pc Config
	if _, err := readJSON(parentPath, &pc); err != nil {
		return nil, err
	}
	if pc.ParentConfig != "" {
		return nil, errors.New("LME follow-up: parent must be a base development run")
	}
	parent, err := loadBase(parentPath, pc)
	if err != nil {
		return nil, err
	}
	oldPin, err := os.ReadFile(filepath.Join(parent.Config.RunDir, "PLAN.sha256"))
	if err != nil || string(oldPin) != string(parent.ID) {
		return nil, errors.New("LME follow-up: parent config differs from its saved plan")
	}
	var inherited Report
	b, err := readJSON(filepath.Join(parent.Config.RunDir, "REPORT.json"), &inherited)
	if err != nil {
		return nil, errors.New("LME follow-up: completed parent REPORT.json required")
	}
	if inherited.PlanID != string(parent.ID) || inherited.Cases != len(parent.cases) || len(inherited.Cells) != 2 {
		return nil, errors.New("LME follow-up: parent report mismatch")
	}
	for _, cell := range []string{static.Raw, static.Hybrid} {
		cr, ok := inherited.Cells[cell]
		if !ok || cr.Denominator != len(parent.cases) {
			return nil, errors.New("LME follow-up: parent denominator mismatch")
		}
	}
	if c.StaticJudgeReport != "" {
		if c.JudgeOnly {
			return nil, errors.New("LME follow-up: StaticJudgeReport is only for the agent phase")
		}
		c.StaticJudgeReport = resolvePath(path, c.StaticJudgeReport)
		var corrected Report
		raw, e := readJSON(c.StaticJudgeReport, &corrected)
		if e != nil {
			return nil, e
		}
		if corrected.ParentPlanID != string(parent.ID) || corrected.PlanID == "" || corrected.Cases != inherited.Cases || len(corrected.Cells) != 2 || corrected.P2Holes != inherited.P2Holes || corrected.P2Money != inherited.P2Money {
			return nil, errors.New("LME follow-up: corrected report differs from base run")
		}
		for _, cell := range []string{static.Raw, static.Hybrid} {
			cr, ok := corrected.Cells[cell]
			old := inherited.Cells[cell]
			if !ok || cr.Denominator != old.Denominator || cr.Money != old.Money || cr.InputTokens != old.InputTokens || cr.OutputTokens != old.OutputTokens || cr.UnknownTokenAttempts != old.UnknownTokenAttempts {
				return nil, errors.New("LME follow-up: corrected report changed inherited answer usage")
			}
		}
		inherited, b = corrected, raw
	}
	if c.RunDir == "" {
		return nil, errors.New("LME follow-up: new RunDir required")
	}
	runDir := resolvePath(path, c.RunDir)
	if runDir == parent.Config.RunDir {
		return nil, errors.New("LME follow-up: RunDir must differ from parent")
	}
	p := *parent
	p.parent = parent
	p.inherited = inherited
	p.Config = parent.Config
	p.Config.RunDir = runDir
	p.Config.ParentConfig = parentPath
	p.Config.JudgeOnly = c.JudgeOnly
	p.Config.StaticJudgeReport = c.StaticJudgeReport
	p.Config.AgentRawMaxUSD, p.Config.AgentDrillMaxUSD = c.AgentRawMaxUSD, c.AgentDrillMaxUSD
	p.Config.JudgeMaxUSD = c.JudgeMaxUSD
	pairs := []struct {
		s   string
		dst *int64
	}{{c.JudgeMaxUSD, &p.judgeCap}, {c.LMERemainingUSD, &p.lmeTotal}, {c.AgentRawMaxUSD, &p.agentRawCap}, {c.AgentDrillMaxUSD, &p.agentDrillCap}}
	if c.JudgeOnly {
		pairs = pairs[:1]
	} else {
		p.Config.LMERemainingUSD = c.LMERemainingUSD
	}
	for _, pair := range pairs {
		v, e := pricetable.DecimalUSDToPico(pair.s, false)
		if e != nil || v <= 0 || v > 100_000_000_000_000 {
			return nil, errors.New("LME follow-up: explicit positive credit and all three caps required")
		}
		*pair.dst = v
	}
	if c.JudgeOnly {
		p.ID, err = ident.HashArray("lme-judge-followup/1", string(parent.ID), string(ident.HashBytes(b)), runDir, strconv.FormatInt(p.judgeCap, 10), string(static.JudgeSchema))
		return &p, err
	}
	limits, _ := json.Marshal([]int64{p.lmeTotal, p.agentRawCap, p.agentDrillCap, p.judgeCap, agentDecisions, agentResultBytes, ContextBytes})
	p.ID, err = ident.HashArray("lme-agent-followup/1", string(parent.ID), string(ident.HashBytes(b)), runDir, string(limits), "lme-agent/1;paired-bootstrap/1", agent.Schema, lme.FramingText, string(static.JudgeSchema))
	return &p, err
}

func (p *Plan) binding(a Adapters, c caseInput, dir, cell string, pin store.ExtractionPin) store.StoreBinding {
	b := store.StoreBinding{StorePath: dir, Auth: auth, SpaceID: c.Source.NamespaceID, Scope: question.ScopeBinding{Split: "lme-dev", ScopeSHA: ident.HashBytes([]byte(c.Binding.SourcesSHA256)), Conversations: c.Question.ContextIDs}, SnapshotSHA: ident.SHA256(c.Binding.SourcesSHA256), Embedder: a.Embed, Rerank: a.Rerank, Embedding: store.ProfilePin{ID: a.Embed.Profile().ID, SettingsSHA: ident.SHA256(p.pins[p.Config.EmbedProfile])}, Reranker: store.ProfilePin{ID: a.Rerank.Profile().ID, SettingsSHA: ident.SHA256(p.pins[p.Config.RerankProfile])}}
	b.Search = model.SearchProfile{EmbeddingProfileID: b.Embedding.ID, RerankerProfileID: b.Reranker.ID, CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, MaxPairs: 50}
	b.Search.ID = model.SearchProfileID(b.Search)
	if cell == static.Hybrid {
		b.Extraction = pin
	}
	return b
}

func (p *Plan) bridgeConfig(db *rundb.DB, scope string, b runner.Backend) armdb.Config {
	return armdb.Config{DB: db, Scope: scope, Backend: b, Timeout: 300 * time.Second, ProfileID: model.RunnerProfileDigest(p.profile), Limits: answerLimits, Price: p.price, ReserveBound: func(_ string, _ int, _ int) (int64, error) {
		return p.price.Reserve(p.profile, runner.Request{Limits: answerLimits})
	}}
}

// Existing indexes must be reused. This wrapper lets Build compute its existing identity
// and verify ready generations, but cannot rebuild an unavailable or changed generation.
type reuseIndexes struct{ store.Service }

func (reuseIndexes) BuildEvidenceIndex(context.Context, model.Auth, model.BuildRequest) (model.GenerationManifest, error) {
	return model.GenerationManifest{}, errors.New("LME follow-up: parent evidence index is not reusable")
}
func (reuseIndexes) BuildBeliefIndex(context.Context, model.Auth, model.BuildRequest) (model.GenerationManifest, error) {
	return model.GenerationManifest{}, errors.New("LME follow-up: parent belief index is not reusable")
}

func (p *Plan) reusedCases(ctx context.Context, a Adapters) (map[string][]static.Case, error) {
	if p.parent == nil {
		return nil, errors.New("LME follow-up: parent required")
	}
	db, err := rundb.OpenReadOnly(p.parent.Config.RunDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	views := map[string][]static.Case{agentRawCell: {}, agentDrillCell: {}}
	var money rundb.Exposure
	holes := 0
	for _, c := range p.cases {
		dir := filepath.Join(p.parent.Config.RunDir, "stores", c.Binding.CaseID)
		var jobID string
		if _, err = readJSON(filepath.Join(dir, "P2-job.json"), &jobID); err != nil {
			return nil, err
		}
		ro, e := sqlite.OpenReadOnly(ctx, dir, nil)
		if e != nil {
			return nil, e
		}
		snap, e := ro.ReadJobSnapshot(ctx, auth, jobID)
		ro.Close()
		if e != nil {
			return nil, e
		}
		r, e := report.BuildReport(snap, report.ReportMeta{Command: "run", GeneratedAt: time.Unix(0, 0)})
		if e != nil {
			return nil, e
		}
		body, _ := json.Marshal(r)
		pin := store.ExtractionPin{ConfigID: snap.Job.ConfigID, JobID: jobID, ReportSHA: ident.HashBytes(body), Holes: len(r.Holes), PlanUnknown: len(snap.Unstarted) > 0}
		holes += len(r.Holes)
		money.SettledPico += snap.Ledger.MeteredPicoUSD
		money.UnknownReservePico += snap.Ledger.UnknownReservedPico
		money.OpenReservePico += snap.Ledger.OpenReservedPico
		for _, cell := range []string{static.Raw, static.Hybrid} {
			b := p.binding(a, c, dir, cell, pin)
			svc, e := store.Open(ctx, b)
			if e != nil {
				return nil, e
			}
			_, key, _ := static.Policy(cell, ContextBytes)
			index, e := store.Build(ctx, reuseIndexes{svc}, b, key)
			svc.Close()
			if e != nil {
				return nil, e
			}
			br, e := armdb.NewBridge(p.parent.bridgeConfig(db, string(p.parent.ID)+":"+cell, a.Luna))
			if e != nil {
				return nil, e
			}
			state, e := br.Load(ctx, arm.TaskKey{CaseID: c.Question.CaseID, Cell: cell})
			if e != nil {
				return nil, e
			}
			if len(state.Steps) == 0 || state.Steps[0].Identity.Snapshot != string(index.ID()) {
				return nil, errors.New("LME follow-up: parent store/index pin changed")
			}
			agentCell := agentRawCell
			if cell == static.Hybrid {
				agentCell = agentDrillCell
			}
			views[agentCell] = append(views[agentCell], static.Case{Question: c.Question, Binding: b, Index: index})
		}
	}
	if holes != p.inherited.P2Holes || money != p.inherited.P2Money {
		return nil, errors.New("LME follow-up: parent P2 snapshot changed")
	}
	return views, nil
}

func (p *Plan) runFollowup(ctx context.Context, a Adapters, progress func(string, int), rep Report) (Report, error) {
	if err := os.MkdirAll(p.Config.RunDir, 0700); err != nil {
		return rep, err
	}
	if err := immutable(filepath.Join(p.Config.RunDir, "PLAN.sha256"), []byte(p.ID)); err != nil {
		return rep, err
	}
	if b, err := os.ReadFile(filepath.Join(p.Config.RunDir, "REPORT.json")); err == nil {
		err = json.Unmarshal(b, &rep)
		return rep, err
	}
	// Check every inherited generation before allocating money or making model calls.
	views, err := p.reusedCases(ctx, a)
	if err != nil {
		return rep, err
	}
	db, err := rundb.Open(p.Config.RunDir)
	if err != nil {
		return rep, err
	}
	defer db.Close()
	funding := rundb.Funding{Source: rundb.FundingLMEOpenAI, LedgerPath: p.Config.LMELedger, TotalCapPico: p.lmeTotal}
	stages := map[string]stage{}
	for _, cell := range []string{agentRawCell, agentDrillCell} {
		cap := p.agentRawCap
		if cell == agentDrillCell {
			cap = p.agentDrillCap
		}
		stages[cell], err = p.fund(db, cell, cap, len(p.cases)*agentDecisions*2, 1, funding)
		if err != nil {
			return rep, err
		}
	}
	judgeStage, err := p.fund(db, "judge", p.judgeCap, 6*len(p.cases), 3, rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: p.Config.AnthropicLedger})
	if err != nil {
		return rep, err
	}
	if err = db.Lease(stages[agentRawCell].scope, "lme-dev", time.Hour, time.Now()); err != nil {
		return rep, err
	}
	if _, err = db.RecoverRunning(time.Now()); err != nil {
		return rep, err
	}
	refs := map[string]static.Reference{}
	for _, c := range p.cases {
		refs[c.Question.CaseID] = static.Reference{Question: c.Question, Label: c.Label}
	}
	var judgeRows []static.JudgeRow
	for _, cell := range []string{agentRawCell, agentDrillCell} {
		s := stages[cell]
		if err = db.Lease(s.scope, "lme-dev", time.Hour, time.Now()); err != nil {
			return rep, err
		}
		parents, e := agent.Run(ctx, p.bridgeConfig(db, s.scope, a.Luna), cell, agent.Caps{Decisions: agentDecisions, ResultBytes: agentResultBytes, TotalBytes: ContextBytes}, views[cell])
		if e != nil {
			return rep, e
		}
		rows, e := static.PrepareJudges(db, s.scope, parents, refs, []byte(p.ID))
		if e != nil {
			return rep, e
		}
		judgeRows = append(judgeRows, rows...)
		rep.Cells[cell], e = cellReport(db, s.scope, rows)
		if e != nil {
			return rep, e
		}
		if progress != nil {
			progress(cell, len(parents))
		}
	}
	if err = p.runJudges(ctx, db, judgeStage, a.Judge, judgeRows, &rep, progress); err != nil {
		return rep, err
	}
	if err = ctx.Err(); err != nil {
		return rep, err
	}
	tokensPerCorrect(&rep)
	rep, err = mergeFollowup(p.inherited, rep)
	if err != nil {
		return rep, err
	}
	return p.settleFollowup(db, []stage{stages[agentRawCell], stages[agentDrillCell], judgeStage}, rep)
}

func cellReport(db *rundb.DB, scope string, rows []static.JudgeRow) (CellReport, error) {
	cr := CellReport{Denominator: len(rows), NonFinal: map[string]int{}}
	for _, r := range rows {
		if r.Request == nil {
			cr.NonFinal[r.Outcome]++
		}
	}
	var err error
	cr.Money, err = db.Exposure(scope)
	if err != nil {
		return cr, err
	}
	tasks, err := db.Tasks(scope)
	if err != nil {
		return cr, err
	}
	for _, t := range tasks {
		atts, e := db.Attempts(t.TaskID)
		if e != nil {
			return cr, e
		}
		for _, at := range atts {
			if at.Usage.InputTokens == nil || at.Usage.OutputTokens == nil {
				cr.UnknownTokenAttempts++
			} else {
				cr.InputTokens += *at.Usage.InputTokens
				cr.OutputTokens += *at.Usage.OutputTokens
			}
		}
	}
	return cr, nil
}

func tokensPerCorrect(rep *Report) {
	for cell, cr := range rep.Cells {
		if cr.Correct > 0 && cr.UnknownTokenAttempts == 0 {
			v := float64(cr.InputTokens+cr.OutputTokens) / float64(cr.Correct)
			cr.TokensPerCorrect = &v
		}
		rep.Cells[cell] = cr
	}
}

// mergeFollowup carries inherited costs once; it never writes them to a ledger.
func mergeFollowup(parent, current Report) (Report, error) {
	if parent.Cases != current.Cases || len(parent.Cells) != 2 || len(current.Cells) != 2 {
		return Report{}, errors.New("LME follow-up: report cells/cases mismatch")
	}
	cells := make(map[string]CellReport, 4)
	for _, pair := range []struct {
		r     Report
		names []string
	}{{parent, []string{static.Raw, static.Hybrid}}, {current, []string{agentRawCell, agentDrillCell}}} {
		for _, name := range pair.names {
			cr, ok := pair.r.Cells[name]
			if !ok || cr.Denominator != current.Cases {
				return Report{}, errors.New("LME follow-up: report denominator mismatch")
			}
			cells[name] = cr
		}
	}
	current.ParentPlanID = parent.PlanID
	current.Cells = cells
	current.P2Money = parent.P2Money
	current.P2Holes = parent.P2Holes
	current.JudgeMoney.SettledPico += parent.JudgeMoney.SettledPico
	current.JudgeMoney.UnknownReservePico += parent.JudgeMoney.UnknownReservePico
	current.JudgeMoney.OpenReservePico += parent.JudgeMoney.OpenReservePico
	return current, nil
}

func (p *Plan) estimateFollowup() (Estimate, error) {
	if p.Config.JudgeOnly {
		return p.estimateJudgeFollowup()
	}
	n := int64(len(p.cases))
	e := Estimate{PlanID: string(p.ID), ParentPlanID: p.inherited.PlanID, Cases: int(n), ContextBytes: ContextBytes, Stages: map[string]StageEstimate{}, EvalCases: p.Config.EvalN, EvalCells: 4, EvalAnswerCallsPerCase: 14, Assumptions: "agent follow-up only; expected 6 decisions/case/cell without technical retries; uncached token proxy is the larger parent static mean plus 2048 input tokens; upper reserves allow 1 technical retry per decision; judge proxy is parent known spend per scheduled judgment; inherited committed costs include held unknowns; no P2/static/old judge calls"}
	spent, err := rundb.CommittedPico(p.Config.LMELedger)
	if err != nil {
		return e, err
	}
	judgeSpent, err := rundb.CommittedPico(p.Config.AnthropicLedger)
	if err != nil {
		return e, err
	}
	left, jleft := max(int64(0), p.lmeTotal-spent), max(int64(0), rundb.AnthropicTotalCapPico-judgeSpent)
	e.LMERemainingUSD, e.AnthropicRemainingUSD = rundb.USD(left), rundb.USD(jleft)
	var input, output, inheritedLME int64
	inheritedLME = p.inherited.P2Money.Total()
	for _, cell := range []string{static.Raw, static.Hybrid} {
		cr := p.inherited.Cells[cell]
		input = max(input, (cr.InputTokens+n-1)/n)
		output = max(output, (cr.OutputTokens+n-1)/n)
		inheritedLME += cr.Money.Total()
	}
	e.InheritedLMEUSD, e.InheritedJudgeUSD = rundb.USD(inheritedLME), rundb.USD(p.inherited.JudgeMoney.Total())
	one, err := estimatedCost(p.price, p.profile, int(input+2048), int(output))
	if err != nil {
		return e, err
	}
	reserve, err := p.price.Reserve(p.profile, runner.Request{Limits: answerLimits})
	if err != nil {
		return e, err
	}
	jreserve, err := p.judgePrice.AnthropicReserve(p.judgeProfile, runner.Request{Limits: p.judgeLimits()})
	if err != nil {
		return e, err
	}
	judgeOne := (p.inherited.JudgeMoney.SettledPico + 2*n - 1) / (2 * n)
	for _, s := range []struct {
		name string
		cap  int64
	}{{agentRawCell, p.agentRawCap}, {agentDrillCell, p.agentDrillCap}} {
		e.Stages[s.name] = StageEstimate{Calls: int(n) * agentDecisions, EstimatedUSD: rundb.USD(n * agentDecisions * one), ReserveUpperUSD: rundb.USD(n * agentDecisions * 2 * reserve), CapUSD: rundb.USD(s.cap)}
	}
	e.Stages["judge"] = StageEstimate{Calls: 2 * int(n), EstimatedUSD: rundb.USD(2 * n * judgeOne), ReserveUpperUSD: rundb.USD(2 * n * 3 * jreserve), CapUSD: rundb.USD(p.judgeCap)}
	newDev := 2 * n * agentDecisions * one
	newJudge := 2 * n * judgeOne
	e.DevLMEEstimateUSD, e.DevJudgeEstimateUSD = rundb.USD(inheritedLME+newDev), rundb.USD(p.inherited.JudgeMoney.Total()+newJudge)
	perCase := (inheritedLME+n-1)/n + 2*agentDecisions*one
	judgePerCase := 4 * judgeOne
	e.EvalLMEEstimateUSD, e.EvalJudgeEstimateUSD = rundb.USD(int64(e.EvalCases)*perCase), rundb.USD(int64(e.EvalCases)*judgePerCase)
	e.RequiredLMECreditUSD = rundb.USD(inheritedLME + newDev + int64(e.EvalCases)*perCase)
	if perCase > 0 && judgePerCase > 0 {
		e.EvalAffordableCases = min(e.EvalCases, int(left/perCase), int(jleft/judgePerCase))
		e.EvalAffordableAfterDevEstimate = min(e.EvalCases, int(max(int64(0), left-newDev)/perCase), int(max(int64(0), jleft-newJudge)/judgePerCase))
	}
	return e, nil
}
