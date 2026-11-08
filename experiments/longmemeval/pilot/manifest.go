package pilot

import (
	"errors"
	"fmt"
	"strings"
)

// ManifestSchema is the schema id of the pilot execution manifest. It is written and hashed
// before the first pilot model call; nothing in it changes afterwards.
const ManifestSchema = "lme-pilot/1"

// NanoUSD is money in nano-USD (1e-9 USD) so ledger values such as 3.343056125 are exact.
type NanoUSD int64

// Budget constants fixed by the owner.
const (
	// LedgerCeilingNano is the cumulative ceiling of the single LME ledger ($100). It includes
	// everything already settled; it is not a new budget.
	LedgerCeilingNano NanoUSD = 100_000_000_000
	// Preliminary incremental stage caps, pinned until the framed dev check; a recalculation
	// needs a new manifest version and caps are never redistributed automatically. They are
	// additional spend on top of SpentBefore, not absolute ledger totals.
	DevCheckCapNano NanoUSD = 3_000_000_000  // framed dev check, incremental
	ExtractCapTerra NanoUSD = 58_000_000_000 // extraction lane gpt-6.1-terra
	ExtractCapLuna  NanoUSD = 7_000_000_000  // extraction lane gpt-6-luna (extraction total $65)
	AnswerCapNano   NanoUSD = 10_000_000_000 // all 250 answers incl. retries
	// Haiku (subscription) limits: calls include protocol retries and take priority over attempts.
	JudgeMaxCallsPilot = 300 // for 250 tasks
	JudgeMaxCallsDev   = 15  // for 5 tasks
	JudgeMaxAttempts   = 3   // total protocol attempts per task (not 1+3)
	MaxModelSlots      = 8   // shared active metered calls per model
	// LedgerPath is the single persistent LME ledger (cost-only dev, framed check, pilot).
	LedgerPath = ".hive-workspace/lme-budget/ledger.jsonl"
)

// Pin is a path (relative to the benchmark root) plus the sha256 of its bytes.
type Pin struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

func (p Pin) ok() bool { return p.Path != "" && p.SHA256 != "" }

// OK reports whether the pin names a file and its hash.
func (p Pin) OK() bool { return p.ok() }

// ModelRole separates the model roles; the answerer and the extractors are distinct profiles.
type ModelRole string

// Model roles.
const (
	RoleExtractor ModelRole = "extractor"
	RoleAnswerer  ModelRole = "answerer"
	RoleJudge     ModelRole = "judge"
)

// ModelProfile pins one model profile (public settings bytes) and its tariff key.
type ModelProfile struct {
	ID            string    `json:"id"` // e.g. "gpt-6-luna-high"; used as CellKey.ExtractorProfile
	Role          ModelRole `json:"role"`
	Backend       string    `json:"backend"` // "openai" for extractors/answerer, "claude-cli" for the judge
	Model         string    `json:"model"`
	Effort        string    `json:"effort,omitempty"`
	ProfileSHA256 string    `json:"profile_sha256"`
	PriceKey      string    `json:"price_key,omitempty"` // empty for the subscription judge: no USD invented
}

// CellSpec is one pilot cell with its own extraction freeze (empty for raw).
type CellSpec struct {
	Cell
	Freeze *Pin `json:"freeze,omitempty"` // extract.Freeze of the extractor+representation; nil for raw
}

// JudgeSpec pins the Haiku-only judge. There is no official gpt-4o judge in the pilot.
type JudgeSpec struct {
	ProfileID       string `json:"profile_id"` // a ModelProfile with Role judge, Backend claude-cli
	Label           string `json:"label"`      // must equal JudgeLabel
	OfficialScore   bool   `json:"official_score"`
	PromptSetSHA256 string `json:"prompt_set_sha256"` // the five prompt texts of judge.go
	ParserID        string `json:"parser_id"`
	GoldFormatID    string `json:"gold_format_id"`
	Concurrency     int    `json:"concurrency"`
	MaxAttempts     int    `json:"max_attempts"` // total protocol attempts per task, <= JudgeMaxAttempts
	MaxTasks        int    `json:"max_tasks"`    // cases x cells x replicates (250)
	MaxCalls        int    `json:"max_calls"`    // hard cap incl. retries, <= JudgeMaxCallsPilot
}

// StageBudget caps one stage. When the cap would be exceeded the stage stops dispatching new
// calls (in-flight calls settle), writes a BudgetStop and leaves the remainder explicit.
type StageBudget struct {
	Stage string  `json:"stage"` // "extract:<lane>", "answer", "judge" (judge: call count only, no USD)
	Cap   NanoUSD `json:"cap_nano_usd"`
}

// BudgetSpec is the money policy. SpentBefore is the actual settled ledger total at freeze
// (cost-only dev $3.343056125 plus the executed dev check); LedgerCeiling is cumulative and
// includes it, so the dev-check cap is never counted again as future spend. Stage caps are
// incremental, inclusive of retries, mandatory, unique and must cover every executed stage
// ("extract:<profile id>" per lane, "answer"). The Haiku judge has no USD cap (subscription);
// its limit is JudgeSpec.MaxCalls.
type BudgetSpec struct {
	LedgerPath     string        `json:"ledger_path"` // LedgerPath
	LedgerSHA256   string        `json:"ledger_sha256_at_freeze"`
	PriceTable     Pin           `json:"price_table"`
	LedgerCeiling  NanoUSD       `json:"ledger_ceiling_nano_usd"`
	SpentBefore    NanoUSD       `json:"spent_before_nano_usd"`
	Stages         []StageBudget `json:"stages"`
	StopOnExceeded bool          `json:"stop_on_exceeded"` // must be true
}

// BudgetStop is written when a stage stops: the exact unexecuted remainder is listed and is
// never replaced by other questions.
type BudgetStop struct {
	Stage      string    `json:"stage"`
	SpentNano  NanoUSD   `json:"spent_nano_usd"`
	Unexecuted []CellKey `json:"unexecuted"`
}

// RetryPolicy mirrors the frozen E1 values (answerexec.DefaultMaxAttempts etc.).
type RetryPolicy struct {
	MaxAttempts    int `json:"max_attempts"`
	TimeoutSeconds int `json:"timeout_seconds"`
	BackoffMillis  int `json:"backoff_millis"`
}

// Lane is one ordered extraction lane: one model, representation A then B.
type Lane struct {
	ExtractorProfile string           `json:"extractor_profile"`
	Order            []Representation `json:"order"` // [A, B]
}

// RunOrder fixes the schedule: Raw answers first (no extraction, cheap), then the lanes run
// in parallel (one per extractor model), each lane running A then B; each representation is
// answered right after its extraction completes.
type RunOrder struct {
	RawFirst bool   `json:"raw_first"`
	Lanes    []Lane `json:"lanes"`
}

// BuildPin ties the run to the exact executable: sha256 of the binary and the clean VCS
// revision embedded in it (the E1 model-bearing commands verify both).
type BuildPin struct {
	BinarySHA256 string `json:"binary_sha256"`
	SourceRev    string `json:"source_revision"`
	Dirty        bool   `json:"dirty"` // must be false
}

// Manifest is lme-pilot/1.
type Manifest struct {
	Schema string `json:"schema"` // ManifestSchema

	// Inputs.
	BenchmarkManifest Pin      `json:"benchmark_manifest"` // lme-benchmark/1 (binds dataset, ids, exports)
	SamplePlan        Pin      `json:"sample_plan"`        // private plan file
	PrivateMap        Pin      `json:"private_map"`        // evaluator-only private-map.jsonl (gold, types, evidence flags; never model-visible)
	PilotSHA256       string   `json:"pilot_sha256"`       // equals SamplePlan.PilotSHA256
	PilotCases        []string `json:"pilot_cases"`        // 50 opaque case ids, sorted
	Replicates        int      `json:"replicates"`         // MainReplicas

	// Request wrapper and framing.
	WrapperID     string `json:"wrapper_id"` // RequestWrapperID
	FramingID     string `json:"framing_id"`
	FramingSHA256 string `json:"framing_sha256"`

	// Cells, models, prompts.
	Cells          []CellSpec     `json:"cells"` // exactly CellCount, canonical order
	Profiles       []ModelProfile `json:"profiles"`
	ExtractPrompts Pin            `json:"extract_prompts"` // frozen E1 A/B prompt+schema bundle hash
	Answer         AnswerSettings `json:"answer"`
	Judge          JudgeSpec      `json:"judge"`

	// Execution policy.
	Budget      BudgetSpec `json:"budget"`
	Concurrency int        `json:"extract_concurrency_per_lane"`
	// ModelSlots is the shared limit of active metered calls PER MODEL across all stages
	// (extraction of both formats, answering, retries): at most MaxModelSlots; two models are
	// therefore at most 2*MaxModelSlots. Haiku has its own Judge.Concurrency and call cap.
	ModelSlots int         `json:"model_slots"`
	Retry      RetryPolicy `json:"retry"`
	Order      RunOrder    `json:"run_order"`
	Build      BuildPin    `json:"build"`
}

// CanonicalCells returns the five pilot cells for the given extractor profile ids
// (luna, terra): raw, then A and B per extractor in the order given.
func CanonicalCells(extractors ...string) []Cell {
	cells := []Cell{{Representation: Raw}}
	for _, e := range extractors {
		cells = append(cells, Cell{A, e}, Cell{B, e})
	}
	return cells
}

// Validate performs trivial structural checks (counts, coupling, pins present, constants). It
// does not touch files; byte-level verification of pins belongs to the runtime.
func (m Manifest) Validate() error {
	if m.Schema != ManifestSchema {
		return fmt.Errorf("manifest: schema %q", m.Schema)
	}
	if !m.BenchmarkManifest.ok() || !m.SamplePlan.ok() || m.PilotSHA256 == "" || !m.ExtractPrompts.ok() || !m.Budget.PriceTable.ok() {
		return errors.New("manifest: missing input pin")
	}
	if m.Replicates != MainReplicas {
		return fmt.Errorf("manifest: replicates %d, pinned %d", m.Replicates, MainReplicas)
	}
	if m.WrapperID != RequestWrapperID || m.FramingID == "" || m.FramingSHA256 == "" {
		return errors.New("manifest: wrapper/framing pin missing")
	}
	if _, err := ExpectedKeys(m.PilotCases, specCells(m.Cells), m.Replicates); err != nil {
		return err
	}
	if len(m.PilotCases) != PilotCases {
		return fmt.Errorf("manifest: %d pilot cases, want %d", len(m.PilotCases), PilotCases)
	}
	if err := m.validateCells(); err != nil {
		return err
	}
	if err := m.Answer.Validate(); err != nil {
		return err
	}
	if err := m.validateJudge(); err != nil {
		return err
	}
	if err := m.validateBudget(); err != nil {
		return err
	}
	if m.Concurrency < 1 || m.Retry.MaxAttempts < 1 || m.Retry.TimeoutSeconds < 1 {
		return errors.New("manifest: concurrency and retry must be positive")
	}
	if m.ModelSlots < 1 || m.ModelSlots > MaxModelSlots || m.Concurrency > m.ModelSlots {
		return fmt.Errorf("manifest: model_slots must be 1..%d and not below the extraction concurrency", MaxModelSlots)
	}
	if err := m.validateOrder(); err != nil {
		return err
	}
	if m.Build.BinarySHA256 == "" || m.Build.SourceRev == "" || m.Build.Dirty {
		return errors.New("manifest: build must pin a binary and a clean revision")
	}
	return nil
}

func specCells(cs []CellSpec) []Cell {
	out := make([]Cell, len(cs))
	for i, c := range cs {
		out[i] = c.Cell
	}
	return out
}

func (m Manifest) profile(id string) (ModelProfile, bool) {
	for _, p := range m.Profiles {
		if p.ID == id {
			return p, true
		}
	}
	return ModelProfile{}, false
}

// Owner-selected model coupling.
const (
	ModelLuna  = "gpt-6-luna"
	ModelTerra = "gpt-6.1-terra"
	ModelHaiku = "haiku" // the judge model name must contain this (case-insensitive)
	EffortHigh = "high"
	BackendCLI = "claude-cli"
	BackendAPI = "openai"
)

func (m Manifest) validateProfiles() error {
	ids := map[string]bool{}
	models := map[string]bool{}
	var ext, ans, jdg int
	for _, p := range m.Profiles {
		if p.ID == "" || p.Model == "" || p.Backend == "" || p.ProfileSHA256 == "" {
			return fmt.Errorf("manifest: profile %q has an empty id, model, backend or settings pin", p.ID)
		}
		if ids[p.ID] {
			return fmt.Errorf("manifest: duplicate profile id %q", p.ID)
		}
		ids[p.ID] = true
		switch p.Role {
		case RoleExtractor:
			ext++
			if p.Backend != BackendAPI || p.Effort != EffortHigh || p.PriceKey == "" || (p.Model != ModelLuna && p.Model != ModelTerra) {
				return fmt.Errorf("manifest: extractor %q must be %s or %s, high, metered", p.ID, ModelLuna, ModelTerra)
			}
			if models[p.Model] {
				return errors.New("manifest: extractor models must be exactly Luna and Terra, once each")
			}
			models[p.Model] = true
		case RoleAnswerer:
			ans++
			if p.Backend != BackendAPI || p.Effort != EffortHigh || p.PriceKey == "" || p.Model != ModelLuna {
				return errors.New("manifest: answerer must be gpt-6-luna high, metered")
			}
		case RoleJudge:
			jdg++
			if p.Backend != BackendCLI || !strings.Contains(strings.ToLower(p.Model), ModelHaiku) || p.PriceKey != "" {
				return errors.New("manifest: judge must be a Haiku model on claude-cli without a price key")
			}
		default:
			return fmt.Errorf("manifest: profile %q has unknown role %q", p.ID, p.Role)
		}
	}
	if ext != 2 || ans != 1 || jdg != 1 {
		return errors.New("manifest: need exactly 2 extractor, 1 answerer and 1 judge profile")
	}
	return nil
}

func (m Manifest) cellExtractors() map[string]bool {
	out := map[string]bool{}
	for _, c := range m.Cells {
		if c.Representation != Raw {
			out[c.ExtractorProfile] = true
		}
	}
	return out
}

func (m Manifest) validateCells() error {
	if len(m.Cells) != CellCount {
		return fmt.Errorf("manifest: %d cells, want %d", len(m.Cells), CellCount)
	}
	if err := m.validateProfiles(); err != nil {
		return err
	}
	raw := 0
	ext := map[string]int{}
	for _, c := range m.Cells {
		switch c.Representation {
		case Raw:
			raw++
			if c.Freeze != nil {
				return errors.New("manifest: raw cell must not have an extraction freeze")
			}
		case A, B:
			if c.Freeze == nil || !c.Freeze.ok() {
				return fmt.Errorf("manifest: cell %s/%s lacks a freeze pin", c.Representation, c.ExtractorProfile)
			}
			p, found := m.profile(c.ExtractorProfile)
			if !found || p.Role != RoleExtractor {
				return fmt.Errorf("manifest: cell extractor %q is not an extractor profile", c.ExtractorProfile)
			}
			ext[c.ExtractorProfile]++
		}
		if err := c.Key("x", 0).Validate(); err != nil {
			return err
		}
	}
	if raw != 1 || len(ext) != 2 {
		return errors.New("manifest: need one raw cell and two extractor profiles")
	}
	for e, n := range ext {
		if n != 2 {
			return fmt.Errorf("manifest: extractor %s needs exactly A and B", e)
		}
	}
	if p, ok := m.profile(m.Answer.AnswererProfile); !ok || p.Role != RoleAnswerer {
		return errors.New("manifest: answerer profile missing")
	}
	return nil
}

func (m Manifest) validateJudge() error {
	j := m.Judge
	if p, ok := m.profile(j.ProfileID); !ok || p.Role != RoleJudge {
		return errors.New("manifest: judge profile missing")
	}
	if j.Label != JudgeLabel || j.OfficialScore {
		return errors.New("manifest: judge results must be labelled haiku-judged, not official")
	}
	if j.PromptSetSHA256 == "" || j.ParserID != JudgeParserID || j.GoldFormatID != GoldFormatID || j.Concurrency < 1 {
		return errors.New("manifest: judge prompt/parser/gold-format pins incomplete")
	}
	if j.MaxTasks != len(m.PilotCases)*CellCount*m.Replicates || j.MaxAttempts < 1 || j.MaxAttempts > JudgeMaxAttempts ||
		j.MaxCalls < j.MaxTasks || j.MaxCalls > JudgeMaxCallsPilot {
		return errors.New("manifest: judge task/attempt/call caps inconsistent")
	}
	return nil
}

func (m Manifest) validateBudget() error {
	b := m.Budget
	if b.LedgerPath != LedgerPath || b.LedgerSHA256 == "" || !b.StopOnExceeded {
		return errors.New("manifest: budget must use the single LME ledger with stop-on-exceeded")
	}
	if b.LedgerCeiling != LedgerCeilingNano || b.SpentBefore < 0 || b.SpentBefore >= b.LedgerCeiling {
		return errors.New("manifest: ledger ceiling must be $100 and include prior spend")
	}
	required := map[string]bool{"answer": true}
	for e := range m.cellExtractors() {
		required["extract:"+e] = true
	}
	room := b.LedgerCeiling - b.SpentBefore // > 0
	seen := map[string]bool{}
	for _, s := range b.Stages {
		if !required[s.Stage] || seen[s.Stage] {
			return fmt.Errorf("manifest: unknown or duplicate stage %q", s.Stage)
		}
		seen[s.Stage] = true
		// Overflow-safe: every cap is compared with the remaining room before subtracting.
		if s.Cap <= 0 || s.Cap > room {
			return fmt.Errorf("manifest: stage %q cap is out of range or exceeds the ledger ceiling", s.Stage)
		}
		room -= s.Cap
	}
	if len(seen) != len(required) {
		return errors.New("manifest: stage caps must cover every executed stage")
	}
	return nil
}

func (m Manifest) validateOrder() error {
	if !m.Order.RawFirst || len(m.Order.Lanes) != 2 {
		return errors.New("manifest: run order needs raw first and two lanes")
	}
	want := m.cellExtractors()
	got := map[string]bool{}
	for _, l := range m.Order.Lanes {
		if len(l.Order) != 2 || l.Order[0] != A || l.Order[1] != B {
			return errors.New("manifest: each lane runs A then B")
		}
		if !want[l.ExtractorProfile] || got[l.ExtractorProfile] {
			return fmt.Errorf("manifest: lane extractor %q is not a unique cell extractor", l.ExtractorProfile)
		}
		got[l.ExtractorProfile] = true
	}
	return nil
}

// ---- pre-pilot framed dev check ----

// The pinned dev case of the framed check and its fixed schedule. One framed case runs through
// all five cells (an end-to-end protocol/cost/latency test). Unframed dev records are never
// reused, so the other two dev cases cannot be answered in A/B cells and are not part of it.
const (
	DevCaseID          = "case_2ddeb307dfe4a2ae9beda9c3357ca7be"
	DevSegments        = 58
	DevExtractionTasks = DevSegments * 4 // A/B x Luna/Terra
	DevAnswerTasks     = CellCount       // one per cell incl. raw
	DevJudgeTasks      = CellCount
)

// DevCheckPlan is the framed dev check: protocol, cost and latency only. No quality statement
// and no verdict is shown to anyone. The Haiku judge runs only to exercise its protocol,
// within JudgeMaxCallsDev.
type DevCheckPlan struct {
	DevCases        []string `json:"dev_cases"`          // exactly [DevCaseID]
	Extractors      []string `json:"extractor_profiles"` // two distinct extractor profile ids
	FramingSHA256   string   `json:"framing_sha256"`
	CeilingNano     NanoUSD  `json:"incremental_cap_nano_usd"` // DevCheckCapNano: a stage cap, not a ledger ceiling
	Segments        int      `json:"segments"`
	ExtractionTasks int      `json:"extraction_tasks"`
	AnswerTasks     int      `json:"answer_tasks"`
	JudgeTasks      int      `json:"judge_tasks"`
	JudgeMaxCalls   int      `json:"judge_max_calls"`
	ReportQuality   bool     `json:"report_quality"`          // must be false
	ReusesOldRecord bool     `json:"reuses_costonly_records"` // must be false
}

// NewDevCheckPlan returns the pinned plan for the given extractor profile ids.
func NewDevCheckPlan(framingSHA string, extractors ...string) DevCheckPlan {
	return DevCheckPlan{DevCases: []string{DevCaseID}, Extractors: extractors, FramingSHA256: framingSHA,
		CeilingNano: DevCheckCapNano, Segments: DevSegments, ExtractionTasks: DevExtractionTasks,
		AnswerTasks: DevAnswerTasks, JudgeTasks: DevJudgeTasks, JudgeMaxCalls: JudgeMaxCallsDev}
}

// Validate requires exactly the pinned plan.
func (p DevCheckPlan) Validate() error {
	if len(p.DevCases) != 1 || p.DevCases[0] != DevCaseID {
		return errors.New("dev check: the only dev case is " + DevCaseID)
	}
	if len(p.Extractors) != 2 || p.Extractors[0] == "" || p.Extractors[1] == "" || p.Extractors[0] == p.Extractors[1] || p.FramingSHA256 == "" {
		return errors.New("dev check: need two distinct extractors and a framing pin")
	}
	if p.CeilingNano != DevCheckCapNano || p.Segments != DevSegments || p.ExtractionTasks != DevExtractionTasks ||
		p.AnswerTasks != DevAnswerTasks || p.JudgeTasks != DevJudgeTasks || p.JudgeMaxCalls != JudgeMaxCallsDev {
		return errors.New("dev check: caps and task counts must equal the pinned schedule")
	}
	if p.ReportQuality || p.ReusesOldRecord {
		return errors.New("dev check: no quality report and no reuse of unframed records")
	}
	return nil
}

// DevCheckMeasurement is one measured framed request attempt (cost, tokens, latency; no answer
// text, no verdict). ID() is unique per (key, stage, segment, attempt), so the many extraction
// requests of one cell and their retries stay distinct under aggregation.
type DevCheckMeasurement struct {
	Key           CellKey `json:"key"`
	Stage         Stage   `json:"stage"`
	Segment       string  `json:"segment,omitempty"` // extraction segment id; empty for answers
	Attempt       int     `json:"attempt"`           // 1-based
	RequestSHA256 string  `json:"request_identity_sha256"`
	InputTokens   int64   `json:"input_tokens"`
	OutputTokens  int64   `json:"output_tokens"`
	Reasoning     int64   `json:"reasoning_tokens"`
	CostNano      NanoUSD `json:"cost_nano_usd"` // always 0 for the subscription judge: no USD is invented
	// UsageKnown / CostKnown say whether the token counters and the USD cost were reported; when
	// false the zero values are "unknown", not "none", and must not feed a budget forecast.
	UsageKnown    bool     `json:"usage_known"`
	CostKnown     bool     `json:"cost_known"`
	LatencyMillis int64    `json:"latency_ms"`
	State         RowState `json:"state"`
	// Judge telemetry (StageJudge only; one measurement per call). Outcome is the protocol
	// outcome of the call (parsed | unparsed | failed | unknown_outcome | stopped); Calls the number of
	// subscription calls it stands for. Neither carries a verdict or answer text.
	Outcome string `json:"protocol_outcome,omitempty"`
	Calls   int    `json:"subscription_calls,omitempty"`
}

// Validate checks the trivial invariants.
func (d DevCheckMeasurement) Validate() error {
	if err := d.Key.Validate(); err != nil {
		return err
	}
	if d.Stage != StageExtract && d.Stage != StageAnswer && d.Stage != StageJudge {
		return errors.New("dev measurement: bad stage")
	}
	if d.Stage == StageJudge {
		if d.CostNano != 0 {
			return errors.New("dev measurement: the subscription judge has no USD cost")
		}
		// One measurement per attempt: a received response (parsed or unparsed) or a failed or
		// unknown-outcome call is exactly one subscription call; a stop before dispatch is zero.
		switch d.Outcome {
		case "parsed", "unparsed", "failed", "unknown_outcome":
			if d.Calls != 1 {
				return fmt.Errorf("dev measurement: outcome %s means exactly one subscription call", d.Outcome)
			}
		case "stopped":
			if d.Calls != 0 {
				return errors.New("dev measurement: a stop before dispatch made no call")
			}
		default:
			return fmt.Errorf("dev measurement: unknown protocol outcome %q", d.Outcome)
		}
	} else if d.Outcome != "" || d.Calls != 0 {
		return errors.New("dev measurement: protocol outcome and call count are judge telemetry")
	}
	if (d.Stage == StageExtract) != (d.Segment != "") || d.Attempt < 1 || d.RequestSHA256 == "" {
		return errors.New("dev measurement: segment (extraction only), attempt and request identity are required")
	}
	return nil
}

// ID is the unique measurement identity.
func (d DevCheckMeasurement) ID() string {
	return fmt.Sprintf("%s|%s|%s|a%d", d.Key, d.Stage, d.Segment, d.Attempt)
}
