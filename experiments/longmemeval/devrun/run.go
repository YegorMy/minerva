package devrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/YegorMy/minerva/embed"
	embedconfig "github.com/YegorMy/minerva/embed/config"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/store"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/experiments/longmemeval/static"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/rerank"
	rerankconfig "github.com/YegorMy/minerva/rerank/config"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

type Adapters struct {
	Luna, Judge runner.Backend
	Embed       embed.Embedder
	Rerank      rerank.Reranker
}

// Adapters constructs live adapters only after the CLI's explicit hosted opt-in.
func (p *Plan) Adapters(allowHosted bool) (Adapters, error) {
	var a Adapters
	var err error
	a.Judge, err = runnerconfig.New(p.judge, runnerconfig.Options{AllowHosted: allowHosted})
	if err != nil {
		return a, err
	}
	if p.Config.JudgeOnly {
		return a, nil
	}
	a.Luna, err = runnerconfig.New(p.luna, runnerconfig.Options{AllowHosted: allowHosted})
	if err != nil {
		return a, err
	}
	es, err := embedconfig.Read(p.Config.EmbedProfile)
	if err != nil {
		return a, err
	}
	if es.Hosted() {
		return a, errors.New("LME dev: local embedding required")
	}
	a.Embed, err = embedconfig.New(es, embedconfig.Options{})
	if err != nil {
		return a, err
	}
	rs, err := rerankconfig.Read(p.Config.RerankProfile)
	if err != nil {
		return a, err
	}
	if rs.Hosted() {
		return a, errors.New("LME dev: local reranker required")
	}
	a.Rerank, err = rerankconfig.New(rs, rerankconfig.Options{})
	return a, err
}

var auth = model.Auth{Principal: "local-owner", Owner: true, Writable: true}

type CellReport struct {
	Correct, Denominator      int
	NonFinal                  map[string]int
	InputTokens, OutputTokens int64
	UnknownTokenAttempts      int
	TokensPerCorrect          *float64
	Money                     rundb.Exposure
}

type Report struct {
	FinancialProtocol string `json:"financial_protocol"`
	ParentPlanID      string `json:",omitempty"`
	PlanID            string
	JudgeLabel        string
	Cases             int
	P2Money           rundb.Exposure
	P2Holes           int
	Cells             map[string]CellReport
	JudgeMoney        rundb.Exposure
}

func immutable(path string, b []byte) error {
	old, err := os.ReadFile(path)
	if err == nil {
		if string(old) != string(b) {
			return errors.New("LME dev: saved configuration differs")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return artifact.WriteFileSync(path, b)
}

// checkRunProtocol refuses an existing archive before plan/report files can be written.
// Missing databases are left absent until inherited source checks have passed.
func checkRunProtocol(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, "run.db")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	d, err := rundb.OpenReadOnly(dir)
	if err != nil {
		return err
	}
	return d.Close()
}

type stage struct{ scope string }

func (p *Plan) openStage(db *rundb.DB, name string, cap int64, calls, attempts int) (stage, error) {
	s := stage{scope: string(p.ID) + ":" + name}
	_, err := db.EnsureRun(rundb.RunSpec{Scope: s.scope, Kind: name, PlanSHA: p.ID, StageCapPico: cap, CallsCap: max(1, calls), Billing: rundb.BillingMetered, MaxAttempts: attempts, Retry: []string{"malformed_json", "schema_violation"}, Extra: string(p.ID)})
	return s, err
}

// Run executes the fixed plan. Paid work stays in Morpheus and the shared Arm/attempt
// executors; on restart their journals decide what can run. Progress carries counts only.
func (p *Plan) Run(ctx context.Context, a Adapters, progress func(string, int)) (Report, error) {
	rep := Report{FinancialProtocol: rundb.FinancialProtocol, PlanID: string(p.ID), JudgeLabel: "Haiku-judged LME (not official score)", Cases: len(p.cases), Cells: map[string]CellReport{}}
	if a.Judge == nil || model.RunnerProfileDigest(a.Judge.Profile()) != model.RunnerProfileDigest(p.judgeProfile) {
		return rep, errors.New("LME dev: missing or different adapters")
	}
	if !p.Config.JudgeOnly && (a.Luna == nil || a.Embed == nil || a.Rerank == nil || model.RunnerProfileDigest(a.Luna.Profile()) != model.RunnerProfileDigest(p.profile)) {
		return rep, errors.New("LME dev: missing or different adapters")
	}
	if _, err := p.Estimate(); err != nil {
		return rep, err
	}
	if p.parent != nil {
		if p.Config.JudgeOnly {
			return p.runJudgeFollowup(ctx, a.Judge, progress, rep)
		}
		return p.runFollowup(ctx, a, progress, rep)
	}
	if err := os.MkdirAll(p.Config.RunDir, 0700); err != nil {
		return rep, err
	}
	if err := checkRunProtocol(p.Config.RunDir); err != nil {
		return rep, err
	}
	if err := immutable(filepath.Join(p.Config.RunDir, "PLAN.sha256"), []byte(p.ID)); err != nil {
		return rep, err
	}
	// A completed run returns its saved report without dispatching more work.
	if b, err := os.ReadFile(filepath.Join(p.Config.RunDir, "REPORT.json")); err == nil {
		if err = json.Unmarshal(b, &rep); err != nil {
			return rep, err
		}
		return rep, nil
	}
	db, err := rundb.Open(p.Config.RunDir)
	if err != nil {
		return rep, err
	}
	defer db.Close()
	stages := map[string]stage{}
	for _, cell := range []string{static.Raw, static.Hybrid} {
		cap := p.rawCap
		if cell == static.Hybrid {
			cap = p.hybridCap
		}
		stages[cell], err = p.openStage(db, cell, cap, len(p.cases), 1)
		if err != nil {
			return rep, err
		}
	}
	judgeStage, err := p.openStage(db, "judge", p.judgeCap, 6*len(p.cases), 3)
	if err != nil {
		return rep, err
	}
	// Lease already holds the existing process flock across every phase of this run.
	owner := "lme-dev"
	if err = db.Lease(stages[static.Raw].scope, owner, time.Hour, time.Now()); err != nil {
		return rep, err
	}
	defer db.Unlease(stages[static.Raw].scope, owner)
	if _, err = db.RecoverRunning(time.Now()); err != nil {
		return rep, err
	}
	cells := map[string][]static.Case{static.Raw: {}, static.Hybrid: {}}
	refs := map[string]static.Reference{}
	prepared := make([]struct {
		pin   store.ExtractionPin
		money rundb.Exposure
		holes int
	}, len(p.cases))
	p2ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, p.Config.P2Concurrency)
	var wg sync.WaitGroup
	var once sync.Once
	var p2Err error
	var progressMu sync.Mutex
	completed := 0
	if progress != nil {
		progress("p2", 0)
	}
launch:
	for i, c := range p.cases {
		select {
		case sem <- struct{}{}:
		case <-p2ctx.Done():
			break launch
		}
		wg.Go(func() {
			defer func() { <-sem }()
			var e error
			prepared[i].pin, prepared[i].money, prepared[i].holes, e = p.prepareStore(p2ctx, a, c)
			if e != nil {
				once.Do(func() { p2Err = e; cancel() })
				return
			}
			progressMu.Lock()
			completed++
			if progress != nil {
				progress("p2", completed)
			}
			progressMu.Unlock()
		})
	}
	wg.Wait()
	if p2Err != nil {
		return rep, p2Err
	}
	for i, c := range p.cases {
		if err = ctx.Err(); err != nil {
			return rep, err
		}
		pin, exposure, holes := prepared[i].pin, prepared[i].money, prepared[i].holes
		rep.P2Money.SettledPico += exposure.SettledPico
		rep.P2Money.UnknownReservePico += exposure.UnknownReservePico
		rep.P2Money.OpenReservePico += exposure.OpenReservePico
		rep.P2Holes += holes
		for _, cell := range []string{static.Raw, static.Hybrid} {
			b := p.binding(a, c, filepath.Join(p.Config.RunDir, "stores", c.Binding.CaseID), cell, pin)
			svc, e := store.Open(ctx, b)
			if e != nil {
				return rep, e
			}
			_, key, _ := static.Policy(cell, ContextBytes)
			index, e := store.Build(ctx, svc, b, key)
			svc.Close()
			if e != nil {
				return rep, e
			}
			cells[cell] = append(cells[cell], static.Case{Question: c.Question, Binding: b, Index: index})
		}
		refs[c.Binding.CaseID] = static.Reference{Question: c.Question, Label: c.Label}
		if progress != nil {
			progress("stores", i+1)
		}
	}
	var judgeRows []static.JudgeRow
	for _, cell := range []string{static.Raw, static.Hybrid} {
		s := stages[cell]
		if err = db.Lease(s.scope, owner, time.Hour, time.Now()); err != nil {
			return rep, err
		}
		cfg := p.bridgeConfig(db, s.scope, a.Luna)
		parents, e := static.RunCell(ctx, cfg, cell, ContextBytes, cells[cell])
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
	// P2 remains authoritative in its product stores; this report only reads their totals.
	b, _ := json.Marshal(rep)
	if err = artifact.WriteFileSync(filepath.Join(p.Config.RunDir, "REPORT.json"), b); err != nil {
		return rep, err
	}
	return rep, ctx.Err()
}

func (p *Plan) prepareStore(ctx context.Context, a Adapters, c caseInput) (store.ExtractionPin, rundb.Exposure, int, error) {
	var pin store.ExtractionPin
	var money rundb.Exposure
	if err := ctx.Err(); err != nil {
		return pin, money, 0, err
	}
	dir := filepath.Join(p.Config.RunDir, "stores", c.Binding.CaseID)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err = os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
			return pin, money, 0, err
		}
		if err = lme.ImportProductStore(ctx, c.Source, dir); err != nil {
			return pin, money, 0, err
		}
	} else if err != nil {
		return pin, money, 0, err
	}
	blobs, err := blobfs.New(filepath.Join(dir, "blobs"))
	if err != nil {
		return pin, money, 0, err
	}
	st, err := sqlite.Open(ctx, dir, blobs)
	if err != nil {
		return pin, money, 0, err
	}
	defer st.Close()
	schema, err := runner.CompileSchema(p.template.Schema)
	if err != nil {
		return pin, money, 0, err
	}
	cfg := model.ExtractionConfig{Version: model.ConfigVersion, PromptSHA256: artifact.SHA256Hex([]byte(p.template.Instructions)), SchemaSHA256: artifact.SHA256Hex(schema.Canonical()), OutputSchemaVer: extraction.OutputSchemaVersion, RunnerProfile: p.profile, RunnerProfileID: model.RunnerProfileDigest(p.profile), SegmentationSpec: segment.SpecSHA256(), SegmentBytes: 16000, WireFormat: model.WireFormatVersion, VisibleParts: model.VisiblePartsVersion, MappingVersion: model.MappingVersion, ResolverVersion: model.ResolverVersion, ApplyPolicy: model.ApplyPolicyVersion, TimePolicy: model.TimePolicyVersion, SourceNamespace: c.Source.NamespaceID}
	spec := model.JobSpec{SpaceID: c.Source.NamespaceID, Principal: auth.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: c.Question.ContextIDs, LedgerID: string(p.ID), PriceTableID: p.price.PriceTableID(), Budget: model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(c.P2Cap), MaxCallsPerWork: 1}}
	jobPath := filepath.Join(dir, "P2-job.json")
	var jobID string
	if b, e := os.ReadFile(jobPath); e == nil {
		if e = json.Unmarshal(b, &jobID); e != nil {
			return pin, money, 0, e
		}
	} else if os.IsNotExist(e) {
		job, e := st.CreateJob(ctx, auth, spec)
		if e != nil {
			return pin, money, 0, e
		}
		jobID = job.ID
		b, _ := json.Marshal(jobID)
		if e = artifact.WriteFileSync(jobPath, b); e != nil {
			return pin, money, 0, e
		}
	} else {
		return pin, money, 0, e
	}
	ex, err := morpheus.New(auth, st, morpheus.BackendGenerator(a.Luna), p.price, nil, morpheus.Config{Owner: "lme-dev", Template: &p.template, Apply: st, CallTimeout: 300 * time.Second})
	if err != nil {
		return pin, money, 0, err
	}
	d, err := morpheus.NewDriver(ex, st, morpheus.DriverConfig{Auth: auth, Space: c.Source.NamespaceID, JobID: jobID, Spec: &spec})
	if err != nil {
		return pin, money, 0, err
	}
	if _, err = d.Run(ctx); err != nil {
		return pin, money, 0, err
	}
	if err = st.Close(); err != nil {
		return pin, money, 0, err
	}
	ro, err := sqlite.OpenReadOnly(ctx, dir, nil)
	if err != nil {
		return pin, money, 0, err
	}
	defer ro.Close()
	snap, err := ro.ReadJobSnapshot(ctx, auth, jobID)
	if err != nil {
		return pin, money, 0, err
	}
	rep, err := report.BuildReport(snap, report.ReportMeta{Command: "run", GeneratedAt: time.Unix(0, 0)})
	if err != nil {
		return pin, money, 0, err
	}
	b, _ := json.Marshal(rep)
	pin = store.ExtractionPin{ConfigID: cfg.ID(), JobID: jobID, ReportSHA: ident.HashBytes(b), Holes: len(rep.Holes), PlanUnknown: len(snap.Unstarted) > 0}
	money = rundb.Exposure{SettledPico: snap.Ledger.MeteredPicoUSD, UnknownReservePico: snap.Ledger.UnknownReservedPico, OpenReservePico: snap.Ledger.OpenReservedPico}
	return pin, money, len(rep.Holes), nil
}
