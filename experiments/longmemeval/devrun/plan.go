// Package devrun wires the exposed LME development sample to existing product and eval runners.
package devrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

const ContextBytes = 49152

// Config names explicit inputs and independent local stage caps in USD decimals.
// Paths resolve relative to the config file; no shared funding credit is implied.
type Config struct {
	FinancialProtocol                                          string
	BenchmarkRoot, ExposureFile, RunDir                        string
	LunaProfile, LunaPriceTable, JudgeProfile, JudgePriceTable string
	EmbedProfile, RerankProfile, PromptFile                    string
	P2MaxUSD, RawMaxUSD, HybridMaxUSD, JudgeMaxUSD             string
	Seed                                                       string
	N, EvalN                                                   int
	P2Concurrency                                              int
	ParentConfig                                               string `json:",omitempty"`
	AgentRawMaxUSD                                             string `json:",omitempty"`
	AgentDrillMaxUSD                                           string `json:",omitempty"`
	JudgeOnly                                                  bool   `json:",omitempty"`
	StaticJudgeReport                                          string `json:",omitempty"`
}

type Exposure struct {
	Schema     string   `json:"schema"`
	CaseIDs    []string `json:"case_ids"`
	PilotCases []string `json:"pilot_cases"`
}

type caseInput struct {
	Binding            lme.CaseBinding
	Question           lme.QuestionRow
	Label              lme.PrivateRow
	Source             lme.SourceNamespace
	Windows, WireBytes int
	P2Cap              int64
}

type Plan struct {
	Config                             Config
	ID                                 ident.SHA256
	cases                              []caseInput
	luna, judge                        runnerconfig.Settings
	profile, judgeProfile              runner.Profile
	price, judgePrice                  *pricetable.Table
	template                           morpheus.RequestTemplate
	p2Cap, rawCap, hybridCap, judgeCap int64
	pins                               map[string]string
	parent                             *Plan
	inherited                          Report
	agentRawCap, agentDrillCap         int64
}

func readJSON(path string, dst any) ([]byte, error) {
	b, err := artifact.ReadFileLimited(path, 256<<20)
	if err != nil {
		return nil, err
	}
	if err = artifact.DecodeKnown(b, dst); err != nil {
		return nil, fmt.Errorf("LME dev: invalid %s", filepath.Base(path))
	}
	return b, nil
}

// Load reads inputs only. It never opens a database, reads credentials or calls a service.
func Load(path string) (*Plan, error) {
	var c Config
	raw, err := artifact.ReadFileLimited(path, 256<<20)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	for key := range fields {
		switch strings.ToLower(key) {
		case "lmeledger", "anthropicledger", "lmeremainingusd":
			return nil, errors.New("LME dev: retired allocation/funding protocol; use FinancialProtocol and independent stage caps in a new run directory")
		}
	}
	if err := artifact.DecodeKnown(raw, &c); err != nil {
		return nil, fmt.Errorf("LME dev: invalid %s", filepath.Base(path))
	}
	if c.FinancialProtocol != rundb.FinancialProtocol {
		return nil, errors.New("LME dev: FinancialProtocol must be " + rundb.FinancialProtocol + "; old funded runs stay on their pinned binary")
	}
	if c.ParentConfig != "" {
		return loadFollowup(path, c)
	}
	if c.JudgeOnly || c.StaticJudgeReport != "" {
		return nil, errors.New("LME follow-up: ParentConfig required")
	}
	return loadBase(path, c)
}

func loadBase(path string, cfg Config) (*Plan, error) {
	p := &Plan{Config: cfg, pins: map[string]string{}}
	c := &p.Config
	for _, s := range []*string{&c.BenchmarkRoot, &c.ExposureFile, &c.RunDir, &c.LunaProfile, &c.LunaPriceTable, &c.JudgeProfile, &c.JudgePriceTable, &c.EmbedProfile, &c.RerankProfile, &c.PromptFile} {
		if *s == "" {
			return nil, errors.New("LME dev: all input paths are required")
		}
		if !filepath.IsAbs(*s) {
			*s = filepath.Join(filepath.Dir(path), *s)
		}
		*s, _ = filepath.Abs(*s)
	}
	if c.N == 0 {
		c.N = 40
	}
	if c.P2Concurrency == 0 {
		c.P2Concurrency = 8
	}
	if c.P2Concurrency < 1 || c.P2Concurrency > 8 {
		return nil, errors.New("LME dev: P2Concurrency must be between 1 and 8")
	}
	if c.Seed == "" {
		c.Seed = "lme-m4b-dev/1"
	}
	if c.N < 1 || c.N > 40 {
		return nil, errors.New("LME dev: invalid sample size")
	}
	var err error
	for _, pair := range []struct {
		s   string
		dst *int64
	}{{c.P2MaxUSD, &p.p2Cap}, {c.RawMaxUSD, &p.rawCap}, {c.HybridMaxUSD, &p.hybridCap}, {c.JudgeMaxUSD, &p.judgeCap}} {
		v, err := pricetable.DecimalUSDToPico(pair.s, false)
		if err != nil || v <= 0 || v > 100_000_000_000_000 {
			return nil, errors.New("LME dev: each stage needs a positive cap of at most $100")
		}
		*pair.dst = v
	}
	// Derive API profiles with a synthetic lookup, never the operator's environment. New
	// constructs these adapters without making requests; CLI providers are excluded.
	for _, pair := range []struct {
		path     string
		settings *runnerconfig.Settings
		profile  *runner.Profile
	}{{c.LunaProfile, &p.luna, &p.profile}, {c.JudgeProfile, &p.judge, &p.judgeProfile}} {
		b, err := os.ReadFile(pair.path)
		if err != nil {
			return nil, err
		}
		*pair.settings, err = runnerconfig.Parse(b)
		if err != nil {
			return nil, err
		}
		if pair.settings.Provider != runnerconfig.ProviderOpenAICompatible && pair.settings.Provider != runnerconfig.ProviderAnthropic {
			return nil, errors.New("LME dev: API profiles required")
		}
		be, err := runnerconfig.New(*pair.settings, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "offline-profile-only", true }})
		if err != nil {
			return nil, err
		}
		*pair.profile = be.Profile()
		p.pins[pair.path] = artifact.SHA256Hex(b)
	}
	if p.luna.Provider != runnerconfig.ProviderOpenAICompatible || p.profile.Model != "gpt-6-luna" || p.profile.ReasoningEffort != "high" || p.profile.MaxOutputTokens != 16000 || p.judge.Provider != runnerconfig.ProviderAnthropic || !strings.HasPrefix(p.judgeProfile.Model, "claude-haiku-") {
		return nil, errors.New("LME dev: Luna high and an Anthropic judge required")
	}
	for _, pair := range []struct {
		path string
		dst  **pricetable.Table
	}{{c.LunaPriceTable, &p.price}, {c.JudgePriceTable, &p.judgePrice}} {
		b, err := os.ReadFile(pair.path)
		if err != nil {
			return nil, err
		}
		*pair.dst, err = pricetable.Parse(b)
		if err != nil {
			return nil, err
		}
		p.pins[pair.path] = artifact.SHA256Hex(b)
		if pair.path == c.LunaPriceTable {
			if _, err = answer.ReserveFor(b, p.profile); err != nil {
				return nil, err
			}
		}
	}
	for _, f := range []string{c.EmbedProfile, c.RerankProfile, c.PromptFile} {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		p.pins[f] = artifact.SHA256Hex(b)
		if f == c.PromptFile {
			p.template = morpheus.RequestTemplate{Instructions: lme.FramingText + "\n" + string(b), Schema: extraction.OutputSchema(), Limits: p2Limits}
		}
	}
	var m lme.Manifest
	b, err := readJSON(filepath.Join(c.BenchmarkRoot, "public", lme.ManifestFile), &m)
	if err != nil {
		return nil, err
	}
	if m.Schema != lme.ManifestSchema || m.Framing.SHA256 != lme.FramingSHA256() {
		return nil, errors.New("LME dev: benchmark/framing mismatch")
	}
	p.pins["benchmark"] = artifact.SHA256Hex(b)
	var ex Exposure
	b, err = readJSON(c.ExposureFile, &ex)
	if err != nil {
		return nil, err
	}
	if ex.Schema != "lme-exposure/1" {
		return nil, errors.New("LME dev: explicit lme-exposure/1 required")
	}
	seenExposure := map[string]bool{}
	for _, id := range ex.CaseIDs {
		if id == "" || seenExposure[id] {
			return nil, errors.New("LME dev: duplicate/empty exposure")
		}
		seenExposure[id] = true
	}
	for _, id := range ex.PilotCases {
		if !seenExposure[id] {
			return nil, errors.New("LME dev: pilot outside exposure")
		}
	}
	if c.EvalN == 0 {
		c.EvalN = 500 - len(ex.CaseIDs)
	}
	if c.EvalN < 1 || c.EvalN > 500 {
		return nil, errors.New("LME dev: invalid eval count")
	}
	p.pins["exposure"] = artifact.SHA256Hex(b)
	labels := map[string]lme.PrivateRow{}
	b, err = os.ReadFile(filepath.Join(c.BenchmarkRoot, "private", lme.PrivateMapFile))
	if err != nil {
		return nil, err
	}
	p.pins["references"] = artifact.SHA256Hex(b)
	if err = artifact.DecodeJSONL(b, func(line []byte) error {
		var r lme.PrivateRow
		if e := json.Unmarshal(line, &r); e != nil {
			return e
		}
		if _, ok := labels[r.CaseID]; ok {
			return errors.New("LME dev: duplicate reference")
		}
		labels[r.CaseID] = r
		return nil
	}); err != nil {
		return nil, err
	}
	ids, err := selectCases(ex.PilotCases, labels, c.N, c.Seed)
	if err != nil {
		return nil, err
	}
	questions := map[string]lme.QuestionRow{}
	b, err = os.ReadFile(filepath.Join(c.BenchmarkRoot, "public", lme.QuestionsFile))
	if err != nil {
		return nil, err
	}
	p.pins["questions"] = artifact.SHA256Hex(b)
	if err = artifact.DecodeJSONL(b, func(line []byte) error {
		var q lme.QuestionRow
		if e := json.Unmarshal(line, &q); e != nil {
			return e
		}
		if _, ok := questions[q.CaseID]; ok {
			return errors.New("LME dev: duplicate question")
		}
		questions[q.CaseID] = q
		return nil
	}); err != nil {
		return nil, err
	}
	bindings := map[string]lme.CaseBinding{}
	for _, cb := range m.Cases {
		bindings[cb.CaseID] = cb
	}
	for _, id := range ids {
		cb, ok := bindings[id]
		q := questions[id]
		if !ok || q.CaseID != id || q.Question == "" {
			return nil, errors.New("LME dev: selected case missing")
		}
		b, err := artifact.ReadInside(filepath.Join(c.BenchmarkRoot, "public"), cb.SourcesPath, 64<<20)
		if err != nil {
			return nil, err
		}
		if artifact.SHA256Hex(b) != cb.SourcesSHA256 {
			return nil, errors.New("LME dev: source pin mismatch")
		}
		ci := caseInput{Binding: cb, Question: q, Label: labels[id]}
		if err = json.Unmarshal(b, &ci.Source); err != nil {
			return nil, errors.New("LME dev: invalid sources")
		}
		for _, s := range ci.Source.Sessions {
			var parts []segment.Part
			for _, t := range s.Turns {
				if t.Content != "" {
					tm := s.Time.Normal
					parts = append(parts, segment.Part{EventID: lme.EventID(ci.Source.NamespaceID, s.ID, t.Ordinal), Revision: 1, Role: t.Role, Time: &tm, Text: []byte(t.Content)})
				}
			}
			r, err := segment.Build(lme.ContextID(ci.Source.NamespaceID, s.ID), parts, 16000)
			if err != nil {
				return nil, err
			}
			ci.Windows += len(r.Segments)
			for _, sg := range r.Segments {
				ci.WireBytes += len(sg.Wire)
			}
		}
		if ci.Windows == 0 {
			return nil, errors.New("LME dev: empty case")
		}
		p.cases = append(p.cases, ci)
	}
	// Allocate by the measured window counts before any call. Integer division leaves
	// less than one pico per window; the first case receives that rounding remainder.
	var windows int64
	for _, ci := range p.cases {
		windows += int64(ci.Windows)
	}
	remaining := p.p2Cap
	for i := range p.cases {
		p.cases[i].P2Cap = p.p2Cap / windows * int64(p.cases[i].Windows)
		remaining -= p.cases[i].P2Cap
	}
	p.cases[0].P2Cap += remaining
	for _, ci := range p.cases {
		if ci.P2Cap <= 0 {
			return nil, errors.New("LME dev: P2 cap cannot fund every selected case")
		}
	}
	idBytes, _ := json.Marshal(struct {
		Config Config
		Pins   map[string]string
		IDs    []string
	}{*c, p.pins, ids})
	p.ID = ident.HashBytes(idBytes)
	return p, nil
}

// Round-robin over deterministic per-stratum ranks gives every represented type (and
// abstention) a turn before taking another. Only the explicitly exposed IDs are eligible.
func selectCases(exposed []string, labels map[string]lme.PrivateRow, n int, seed string) ([]string, error) {
	strata := map[string][]string{}
	seen := map[string]bool{}
	for _, id := range exposed {
		r, ok := labels[id]
		if !ok || id == "" || seen[id] {
			return nil, errors.New("LME dev: exposure contains missing/duplicate case")
		}
		seen[id] = true
		k := r.QuestionType
		if r.Abstention {
			k = "abstention"
		}
		strata[k] = append(strata[k], id)
	}
	if len(seen) < n || n < len(strata) {
		return nil, errors.New("LME dev: insufficient sample for strata")
	}
	keys := make([]string, 0, len(strata))
	for k, ids := range strata {
		keys = append(keys, k)
		sort.Slice(ids, func(i, j int) bool {
			return artifact.SHA256Hex([]byte(seed+"\x00"+ids[i])) < artifact.SHA256Hex([]byte(seed+"\x00"+ids[j]))
		})
	}
	slices.Sort(keys)
	var out []string
	for round := 0; len(out) < n; round++ {
		for _, k := range keys {
			if round < len(strata[k]) && len(out) < n {
				out = append(out, strata[k][round])
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

var (
	p2Limits     = runner.Limits{MaxInputBytes: 24576, MaxOutputBytes: 1 << 20, MaxOutputTokens: 16000}
	answerLimits = runner.Limits{MaxInputBytes: 65536, MaxOutputBytes: 1 << 20, MaxOutputTokens: 16000}
)
