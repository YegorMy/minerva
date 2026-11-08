package pilot

import (
	"errors"
	"fmt"
)

// ManifestSchema is the schema id of the pilot execution manifest. It is written and hashed
// before the first pilot model call; nothing in it changes afterwards.
const ManifestSchema = "lme-pilot/1"

// NanoUSD is money in nano-USD (1e-9 USD) so ledger values such as 3.343056125 are exact.
type NanoUSD int64

// Budget constants fixed by the owner.
const (
	CeilingNano NanoUSD = 100_000_000_000 // $100 total in the single LME ledger
	// LedgerPath is the single persistent LME ledger (cost-only dev, framed check, pilot).
	LedgerPath = ".hive-workspace/lme-budget/ledger.jsonl"
)

// Pin is a path (relative to the benchmark root) plus the sha256 of its bytes.
type Pin struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

func (p Pin) ok() bool { return p.Path != "" && p.SHA256 != "" }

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
	MaxAttempts     int    `json:"max_attempts"`
}

// StageBudget caps one stage. When the cap would be exceeded the stage stops dispatching new
// calls (in-flight calls settle), writes a BudgetStop and leaves the remainder explicit.
type StageBudget struct {
	Stage string  `json:"stage"` // "extract:<lane>", "answer", "judge" (judge: call count only, no USD)
	Cap   NanoUSD `json:"cap_nano_usd"`
}

// BudgetSpec is the money policy. SpentBefore is the settled ledger total at manifest time
// ($3.343056125 cost-only dev); Ceiling includes it. Stage caps are inclusive of retries.
type BudgetSpec struct {
	LedgerPath     string        `json:"ledger_path"` // LedgerPath
	LedgerSHA256   string        `json:"ledger_sha256_at_freeze"`
	PriceTable     Pin           `json:"price_table"`
	Ceiling        NanoUSD       `json:"ceiling_nano_usd"`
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
	Budget      BudgetSpec  `json:"budget"`
	Concurrency int         `json:"extract_concurrency_per_lane"`
	Retry       RetryPolicy `json:"retry"`
	Order       RunOrder    `json:"run_order"`
	Build       BuildPin    `json:"build"`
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

func (m Manifest) validateCells() error {
	if len(m.Cells) != CellCount {
		return fmt.Errorf("manifest: %d cells, want %d", len(m.Cells), CellCount)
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
	p, ok := m.profile(j.ProfileID)
	if !ok || p.Role != RoleJudge || p.Backend != "claude-cli" {
		return errors.New("manifest: judge must be a claude-cli profile")
	}
	if j.Label != JudgeLabel || j.OfficialScore {
		return errors.New("manifest: judge results must be labelled haiku-judged, not official")
	}
	if j.PromptSetSHA256 == "" || j.ParserID != JudgeParserID || j.GoldFormatID != GoldFormatID || j.Concurrency < 1 || j.MaxAttempts < 1 {
		return errors.New("manifest: judge prompt/parser/gold-format pins incomplete")
	}
	return nil
}

func (m Manifest) validateBudget() error {
	b := m.Budget
	if b.LedgerPath != LedgerPath || b.LedgerSHA256 == "" || !b.StopOnExceeded {
		return errors.New("manifest: budget must use the single LME ledger with stop-on-exceeded")
	}
	if b.Ceiling != CeilingNano || b.SpentBefore < 0 || b.SpentBefore >= b.Ceiling {
		return errors.New("manifest: ceiling must be $100 and include prior spend")
	}
	var sum NanoUSD
	for _, s := range b.Stages {
		if s.Stage == "" || s.Cap < 0 {
			return errors.New("manifest: bad stage budget")
		}
		sum += s.Cap
	}
	if sum+b.SpentBefore > b.Ceiling {
		return errors.New("manifest: stage caps plus prior spend exceed the ceiling")
	}
	return nil
}

func (m Manifest) validateOrder() error {
	if !m.Order.RawFirst || len(m.Order.Lanes) != 2 {
		return errors.New("manifest: run order needs raw first and two lanes")
	}
	for _, l := range m.Order.Lanes {
		if len(l.Order) != 2 || l.Order[0] != A || l.Order[1] != B {
			return errors.New("manifest: each lane runs A then B")
		}
		if p, ok := m.profile(l.ExtractorProfile); !ok || p.Role != RoleExtractor {
			return fmt.Errorf("manifest: lane extractor %q unknown", l.ExtractorProfile)
		}
	}
	return nil
}

// ---- pre-pilot framed dev check ----

// DevCheckPlan is the small framed dev check on the 3 dev cases before the pilot freeze. It
// measures framed request cost and latency and answering cost only; no quality conclusion is
// drawn and no judge runs. Its ledger rows are separate runs of the same ledger.
type DevCheckPlan struct {
	DevCases        []string `json:"dev_cases"` // 3 opaque ids, disjoint from pilot
	FramingSHA256   string   `json:"framing_sha256"`
	Extractors      []string `json:"extractor_profiles"`
	CeilingNano     NanoUSD  `json:"ceiling_nano_usd"` // proposed 5 USD; inside the 100 total
	AnswerPerCell   bool     `json:"answer_every_dev_cell"`
	ReportQuality   bool     `json:"report_quality"`          // must be false
	ReusesOldRecord bool     `json:"reuses_costonly_records"` // must be false
}

// Validate checks the trivial invariants.
func (p DevCheckPlan) Validate() error {
	if len(p.DevCases) != 3 || len(p.Extractors) != 2 || p.FramingSHA256 == "" {
		return errors.New("dev check: need 3 dev cases, 2 extractors and a framing pin")
	}
	if p.ReportQuality || p.ReusesOldRecord || p.CeilingNano <= 0 || p.CeilingNano > CeilingNano {
		return errors.New("dev check: no quality report, no reuse of unframed records, positive ceiling")
	}
	return nil
}

// DevCheckMeasurement is one measured framed request. It carries cost, tokens and latency
// only: no answer text, no verdict.
type DevCheckMeasurement struct {
	Key           CellKey  `json:"key"`
	Stage         Stage    `json:"stage"`
	RequestSHA256 string   `json:"request_identity_sha256"`
	InputTokens   int64    `json:"input_tokens"`
	OutputTokens  int64    `json:"output_tokens"`
	Reasoning     int64    `json:"reasoning_tokens"`
	CostNano      NanoUSD  `json:"cost_nano_usd"`
	LatencyMillis int64    `json:"latency_ms"`
	State         RowState `json:"state"`
}
