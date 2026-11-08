package pilotrun

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"time"

	"aluna/minerva/embed"
	embedconfig "aluna/minerva/embed/config"
	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/extract"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/internal/retrieval"
	"aluna/minerva/model"
	"aluna/minerva/rerank"
	rerankconfig "aluna/minerva/rerank/config"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

// ProfileInput describes one model profile for the manifest writer; the profile hash is the
// sha256 of the exact settings bytes at SettingsPath.
type ProfileInput struct {
	ID           string          `json:"id"`
	Role         pilot.ModelRole `json:"role"`
	Backend      string          `json:"backend"`
	Model        string          `json:"model"`
	Effort       string          `json:"effort,omitempty"`
	SettingsPath string          `json:"settings_path"`
	PriceKey     string          `json:"price_key,omitempty"`
}

// ManifestInputs is the input of `pilot-manifest`. Relative paths resolve against the inputs file.
type ManifestInputs struct {
	BenchmarkManifest string                       `json:"benchmark_manifest"` // lme-v1/public/manifest.json
	SamplePlan        string                       `json:"sample_plan"`        // lme-v1/private/sample-plan.json
	PrivateMap        string                       `json:"private_map"`        // lme-v1/private/private-map.jsonl (case ids of the plan only)
	PriceTable        string                       `json:"price_table"`
	Ledger            string                       `json:"ledger"`
	Profiles          []ProfileInput               `json:"profiles"`
	Freezes           map[string]map[string]string `json:"freezes"` // extractor profile id -> {"A": path, "B": path}
	EmbeddingSettings string                       `json:"embedding_settings"`
	RerankerSettings  string                       `json:"reranker_settings"`
	ExtractConc       int                          `json:"extract_concurrency_per_lane"`
	ModelSlots        int                          `json:"model_slots"`
	JudgeConc         int                          `json:"judge_concurrency"`
	// Optional overrides of the preliminary caps (nano-USD); zero keeps the pinned values.
	CapTerra, CapLuna, CapAnswer int64
}

func resolve(base, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(filepath.Dir(base), p)
}

func readSHA(path string) ([]byte, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	return b, sha(b), nil
}

// PilotCaseIDs maps the plan's private pilot original ids to the opaque case ids through the
// private map (code only), sorted.
func PilotCaseIDs(planPath, privateMap string) ([]string, error) {
	pb, err := os.ReadFile(planPath)
	if err != nil {
		return nil, err
	}
	var plan longmemeval.SamplePlan
	if err := json.Unmarshal(pb, &plan); err != nil || plan.Validate() != nil {
		return nil, errors.New("sample plan is invalid")
	}
	want := map[string]bool{}
	for _, id := range plan.PilotIDs {
		want[id] = true
	}
	f, err := os.Open(privateMap)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	dec := json.NewDecoder(f)
	for dec.More() {
		var r longmemeval.PrivateRow
		if err := dec.Decode(&r); err != nil {
			return nil, err
		}
		if want[r.OriginalID] {
			out = append(out, r.CaseID)
		}
	}
	sort.Strings(out)
	if len(out) != pilot.PilotCases {
		return nil, fmt.Errorf("private map yields %d pilot cases, want %d", len(out), pilot.PilotCases)
	}
	return out, nil
}

// BuildPinOfExecutable pins the running binary and its clean VCS revision.
func BuildPinOfExecutable() (pilot.BuildPin, error) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return pilot.BuildPin{}, errors.New("no build info")
	}
	set := map[string]string{}
	for _, s := range info.Settings {
		set[s.Key] = s.Value
	}
	path, err := os.Executable()
	if err != nil {
		return pilot.BuildPin{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return pilot.BuildPin{}, err
	}
	return pilot.BuildPin{BinarySHA256: sha(b), SourceRev: set["vcs.revision"], Dirty: set["vcs.modified"] != "false"}, nil
}

// VerifyExecutable refuses to start a model-bearing command unless the running binary and its
// clean revision equal the manifest's build pin.
func VerifyExecutable(want pilot.BuildPin) error {
	got, err := BuildPinOfExecutable()
	if err != nil {
		return err
	}
	if got.Dirty || got.SourceRev == "" || got != want {
		return errors.New("the running binary differs from the manifest build pin (build from the committed, clean revision)")
	}
	return nil
}

// FrozenPromptBundle is the pin of the frozen E1 A/B prompt, schema and input-format bundle.
func FrozenPromptBundle() pilot.Pin {
	h, _ := artifact.HashArray("e1-frozen-bundle/1", extract.FrozenCommonSHA256, extract.FrozenPromptASHA256, extract.FrozenPromptBSHA256,
		extract.FrozenSchemaSHA256, extract.FrozenInputFormatSHA256)
	return pilot.Pin{Path: "e1-opus-frozen", SHA256: h}
}

// BuildManifest assembles and validates lme-pilot/1 from the inputs. It reads file bytes for
// every pin but starts no model and takes no key.
func BuildManifest(inputsPath string) (pilot.Manifest, error) {
	var in ManifestInputs
	b, err := os.ReadFile(inputsPath)
	if err != nil {
		return pilot.Manifest{}, err
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return pilot.Manifest{}, err
	}
	p := func(s string) string { return resolve(inputsPath, s) }
	var m pilot.Manifest
	m.Schema, m.Replicates, m.WrapperID = pilot.ManifestSchema, pilot.MainReplicas, pilot.RequestWrapperID
	m.FramingID, m.FramingSHA256 = longmemeval.FramingID, longmemeval.FramingSHA256()
	_, bsha, err := readSHA(p(in.BenchmarkManifest))
	if err != nil {
		return m, err
	}
	m.BenchmarkManifest = pilot.Pin{Path: p(in.BenchmarkManifest), SHA256: bsha}
	pb, psha, err := readSHA(p(in.SamplePlan))
	if err != nil {
		return m, err
	}
	m.SamplePlan = pilot.Pin{Path: p(in.SamplePlan), SHA256: psha}
	var plan longmemeval.SamplePlan
	if json.Unmarshal(pb, &plan) != nil {
		return m, errors.New("sample plan is undecodable")
	}
	m.PilotSHA256 = plan.PilotSHA256
	if m.PilotCases, err = PilotCaseIDs(p(in.SamplePlan), p(in.PrivateMap)); err != nil {
		return m, err
	}
	if _, ptsha, err := readSHA(p(in.PriceTable)); err == nil {
		m.Budget.PriceTable = pilot.Pin{Path: p(in.PriceTable), SHA256: ptsha}
	} else {
		return m, err
	}
	m.ExtractPrompts = FrozenPromptBundle()

	var luna, terra string
	for _, pi := range in.Profiles {
		_, ssha, err := readSHA(p(pi.SettingsPath))
		if err != nil {
			return m, err
		}
		m.Profiles = append(m.Profiles, pilot.ModelProfile{ID: pi.ID, Role: pi.Role, Backend: pi.Backend, Model: pi.Model, Effort: pi.Effort, ProfileSHA256: ssha, PriceKey: pi.PriceKey})
		if pi.Role == pilot.RoleExtractor {
			switch pi.Model {
			case pilot.ModelLuna:
				luna = pi.ID
			case pilot.ModelTerra:
				terra = pi.ID
			}
		}
	}
	if luna == "" || terra == "" {
		return m, errors.New("manifest inputs need a Luna and a Terra extractor profile")
	}
	for _, c := range pilot.CanonicalCells(luna, terra) {
		cs := pilot.CellSpec{Cell: c}
		if c.Representation != pilot.Raw {
			path := in.Freezes[c.ExtractorProfile][string(c.Representation)]
			if path == "" {
				return m, fmt.Errorf("no freeze for %s/%s", c.Representation, c.ExtractorProfile)
			}
			_, fsha, err := readSHA(p(path))
			if err != nil {
				return m, err
			}
			cs.Freeze = &pilot.Pin{Path: p(path), SHA256: fsha}
		}
		m.Cells = append(m.Cells, cs)
	}
	_, esha, err := readSHA(p(in.EmbeddingSettings))
	if err != nil {
		return m, err
	}
	_, rsha, err := readSHA(p(in.RerankerSettings))
	if err != nil {
		return m, err
	}
	emb, err := embedconfig.Read(p(in.EmbeddingSettings))
	if err != nil {
		return m, err
	}
	rr, err := rerankconfig.Read(p(in.RerankerSettings))
	if err != nil {
		return m, err
	}
	instr, schema := harness.AnswerProtocol()
	var answerer string
	for _, pi := range in.Profiles {
		if pi.Role == pilot.RoleAnswerer {
			answerer = pi.ID
		}
	}
	proj := retrieval.DefaultProjection()
	m.Answer = pilot.AnswerSettings{TopK: pilot.PinnedTopK, Rerank: true, MaxPayloadBytes: pilot.PinnedMaxPayloadBytes,
		SelectionRule: pilot.SelectionRuleScorePack, OrderingRule: pilot.OrderingChronological, UnitRenderSHA: UnitRenderSHA(),
		EmbeddingID: emb.Model, EmbeddingSHA: esha, RerankerID: rr.Model, RerankerSHA: rsha,
		ProjectionID: proj.ID, ProjectionSHA: sha([]byte(proj.ID)), AnswerPromptSHA: sha([]byte(instr)), AnswerSchemaSHA: sha(schema), AnswererProfile: answerer}
	var judge string
	for _, pi := range in.Profiles {
		if pi.Role == pilot.RoleJudge {
			judge = pi.ID
		}
	}
	jc := in.JudgeConc
	if jc < 1 {
		jc = 2
	}
	m.Judge = pilot.JudgeSpec{ProfileID: judge, Label: pilot.JudgeLabel, PromptSetSHA256: PromptSetSHA256(), ParserID: pilot.JudgeParserID,
		GoldFormatID: pilot.GoldFormatID, Concurrency: jc, MaxAttempts: pilot.JudgeMaxAttempts,
		MaxTasks: len(m.PilotCases) * pilot.CellCount * m.Replicates, MaxCalls: pilot.JudgeMaxCallsPilot}
	lb, lsha, err := readSHA(p(in.Ledger))
	if err != nil {
		return m, err
	}
	_ = lb
	tot, err := artifact.OpenLedger(p(in.Ledger)).Totals()
	if err != nil {
		return m, err
	}
	committed, err := tot.Committed()
	if err != nil {
		return m, err
	}
	cap := func(v, def int64) pilot.NanoUSD {
		if v > 0 {
			return pilot.NanoUSD(v)
		}
		return pilot.NanoUSD(def)
	}
	m.Budget.LedgerPath, m.Budget.LedgerSHA256, m.Budget.LedgerCeiling = pilot.LedgerPath, lsha, pilot.LedgerCeilingNano
	m.Budget.SpentBefore, m.Budget.StopOnExceeded = pilot.NanoUSD(int64(committed)/nanoToPico), true
	m.Budget.Stages = []pilot.StageBudget{{Stage: "answer", Cap: cap(in.CapAnswer, int64(pilot.AnswerCapNano))},
		{Stage: "extract:" + terra, Cap: cap(in.CapTerra, int64(pilot.ExtractCapTerra))},
		{Stage: "extract:" + luna, Cap: cap(in.CapLuna, int64(pilot.ExtractCapLuna))}}
	m.Concurrency, m.ModelSlots = in.ExtractConc, in.ModelSlots
	if m.Concurrency == 0 {
		m.Concurrency = 4
	}
	if m.ModelSlots == 0 {
		m.ModelSlots = pilot.MaxModelSlots
	}
	m.Retry = pilot.RetryPolicy{MaxAttempts: 3, TimeoutSeconds: 300, BackoffMillis: 10000}
	m.Order = pilot.RunOrder{RawFirst: true, Lanes: []pilot.Lane{{ExtractorProfile: terra, Order: []pilot.Representation{pilot.A, pilot.B}},
		{ExtractorProfile: luna, Order: []pilot.Representation{pilot.A, pilot.B}}}}
	if m.Build, err = BuildPinOfExecutable(); err != nil {
		return m, err
	}
	return m, m.Validate()
}

// MarshalManifest renders the manifest canonically (indented JSON, trailing newline).
func MarshalManifest(m pilot.Manifest) ([]byte, error) {
	b, err := json.MarshalIndent(m, "", " ")
	return append(b, '\n'), err
}

// LoadManifest reads and strictly decodes a manifest file; it returns the sha256 of its bytes.
func LoadManifest(path string) (pilot.Manifest, string, error) {
	var m pilot.Manifest
	b, err := os.ReadFile(path)
	if err != nil {
		return m, "", err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, "", err
	}
	return m, sha(b), m.Validate()
}

// RunConfig is the launcher's machine-local configuration (paths only; no secrets).
type RunConfig struct {
	Manifest          string            `json:"manifest"`
	PublicRoot        string            `json:"public_root"` // lme-v1/public
	PrivateMap        string            `json:"private_map"` // lme-v1/private/private-map.jsonl
	RunRoot           string            `json:"run_root"`    // all journals, retrieval, answers, judge, reports
	Ledger            string            `json:"ledger_path"` // the single LME ledger
	ProfileSettings   map[string]string `json:"profile_settings"`
	EmbeddingSettings string            `json:"embedding_settings"`
	RerankerSettings  string            `json:"reranker_settings"`
	BlindSeed         string            `json:"blind_seed,omitempty"` // default RunRoot/private/blind-seed (created 0600)
	AllowHosted       bool              `json:"allow_hosted"`
}

// LoadEnv verifies every pin of the manifest against the files on disk and builds the real
// environment (runner backends, local embedder and reranker, ledger, shared per-model gates).
// It reads settings files but never an API key value; backends read their key variable by name.
func LoadEnv(cfgPath string, dev, checkBuild bool) (*Env, error) {
	var cfg RunConfig
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	p := func(s string) string { return resolve(cfgPath, s) }
	m, msha, err := LoadManifest(p(cfg.Manifest))
	if err != nil {
		return nil, err
	}
	if checkBuild {
		if err := VerifyExecutable(m.Build); err != nil {
			return nil, err
		}
	}
	e := &Env{M: m, ManifestSHA: msha, Dev: dev, RunRoot: p(cfg.RunRoot), PublicRoot: p(cfg.PublicRoot), AllowHosted: cfg.AllowHosted,
		Backends: map[string]runner.Backend{}, Settings: map[string][]byte{}, FreezePath: map[pilot.Cell]string{}, Gates: map[string]Gate{},
		Private: map[string]PrivateInfo{}, CaseIn: map[string]CaseInputs{}, Backoff: []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second},
		ExtractBackoff: nil}
	pin := func(what string, pn pilot.Pin, path string) ([]byte, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if sha(b) != pn.SHA256 {
			return nil, fmt.Errorf("%s differs from its manifest pin", what)
		}
		return b, nil
	}
	if _, err := pin("benchmark manifest", m.BenchmarkManifest, m.BenchmarkManifest.Path); err != nil {
		return nil, err
	}
	var bm longmemeval.Manifest
	bb, _ := os.ReadFile(m.BenchmarkManifest.Path)
	if err := json.Unmarshal(bb, &bm); err != nil {
		return nil, err
	}
	if bm.Framing.SHA256 != longmemeval.FramingSHA256() || m.FramingSHA256 != bm.Framing.SHA256 {
		return nil, errors.New("framing sha differs between the benchmark manifest, the manifest and the code")
	}
	pt, err := pin("price table", m.Budget.PriceTable, m.Budget.PriceTable.Path)
	if err != nil {
		return nil, err
	}
	if e.Price, e.PriceSHA, err = artifact.ReadPriceTable(pt); err != nil {
		return nil, err
	}
	e.Ledger = artifact.OpenLedger(p(cfg.Ledger))
	slots := map[string]Gate{}
	for _, pr := range m.Profiles {
		path := p(cfg.ProfileSettings[pr.ID])
		sb, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("profile %s: %w", pr.ID, err)
		}
		if sha(sb) != pr.ProfileSHA256 {
			return nil, fmt.Errorf("profile %s settings differ from the manifest pin", pr.ID)
		}
		st, err := runnerconfig.Parse(sb)
		if err != nil {
			return nil, err
		}
		if e.Backends[pr.ID], err = runnerconfig.New(st, runnerconfig.Options{AllowHosted: cfg.AllowHosted}); err != nil {
			return nil, err
		}
		e.Settings[pr.ID] = sb
		if pr.Role != pilot.RoleJudge && slots[pr.Model] == nil {
			slots[pr.Model] = NewSlots(m.ModelSlots)
		}
	}
	e.Gates = slots
	for _, cs := range m.Cells {
		if cs.Freeze != nil {
			if _, err := pin("freeze", *cs.Freeze, cs.Freeze.Path); err != nil {
				return nil, err
			}
			e.FreezePath[cs.Cell] = cs.Freeze.Path
		}
	}
	eb, err := os.ReadFile(p(cfg.EmbeddingSettings))
	if err != nil || sha(eb) != m.Answer.EmbeddingSHA {
		return nil, errors.New("embedding settings differ from the manifest pin")
	}
	rb, err := os.ReadFile(p(cfg.RerankerSettings))
	if err != nil || sha(rb) != m.Answer.RerankerSHA {
		return nil, errors.New("reranker settings differ from the manifest pin")
	}
	es, err := embedconfig.Parse(eb)
	if err != nil {
		return nil, err
	}
	rs, err := rerankconfig.Parse(rb)
	if err != nil {
		return nil, err
	}
	var emb embed.Embedder
	var rk rerank.Reranker
	if emb, err = embedconfig.New(es, embedconfig.Options{AllowHosted: cfg.AllowHosted}); err != nil {
		return nil, err
	}
	if rk, err = rerankconfig.New(rs, rerankconfig.Options{AllowHosted: cfg.AllowHosted}); err != nil {
		return nil, err
	}
	sp := model.SearchProfile{EmbeddingProfileID: model.EmbeddingProfileID(emb.Profile()), RerankerProfileID: model.RerankerProfileID(rk.Profile()),
		CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: pilot.PinnedTopK, MaxPairs: pilot.PinnedTopK}
	sp.ID = model.SearchProfileID(sp)
	if err := sp.Validate(); err != nil {
		return nil, err
	}
	if retrieval.DefaultProjection().ID != m.Answer.ProjectionID {
		return nil, errors.New("projection differs from the manifest pin")
	}
	e.Ranker = LocalRanker{Embedder: emb, Reranker: rk, Embedding: emb.Profile(), Search: sp}

	pi, loc, err := LoadPrivate(p(cfg.PrivateMap))
	if err != nil {
		return nil, err
	}
	e.Private = pi
	qs, err := LoadQuestions(filepath.Join(e.PublicRoot, "questions.jsonl"))
	if err != nil {
		return nil, err
	}
	e.Cases = m.PilotCases
	if dev {
		e.Cases = []string{pilot.DevCaseID}
	}
	for _, id := range e.Cases {
		if e.CaseIn[id], err = LoadCaseInputs(e.PublicRoot, bm, id, loc, qs); err != nil {
			return nil, err
		}
		if _, ok := pi[id]; !ok {
			return nil, fmt.Errorf("case %s has no private row", id)
		}
	}
	seed := p(cfg.BlindSeed)
	if cfg.BlindSeed == "" {
		seed = filepath.Join(e.RunRoot, "private", "blind-seed")
	}
	if e.BlindSeed, err = os.ReadFile(seed); os.IsNotExist(err) {
		e.BlindSeed = make([]byte, 32)
		if _, err := rand.Read(e.BlindSeed); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(seed), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(seed, e.BlindSeed, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	e.Log = func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	return e, nil
}
