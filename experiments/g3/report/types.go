// Package report is the read side of the G3 cal run: the coverage diagnostics, the execution
// snapshot, the S1 comparison and the settlement of the allocations. It contacts no model and
// reads no key; the snapshot is built from durable artifacts only.
package report

import (
	"encoding/json"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/store"
)

// Required guardrail dispositions (decisions, S1): a disposition is recorded before the cal
// scores are revealed. A missing or open one makes a selection conditional.
var RequiredGuardrails = []string{"actor_time_loss", "source_first_omission", "scope_protocol_defect"}

// Selection reasons.
const (
	ReasonCorrect        ident.Code = "correct"
	ReasonTieBreakCost   ident.Code = "tie_break_cost"
	ReasonTieBreakLat    ident.Code = "tie_break_latency"
	ReasonCostUnknown    ident.Code = "cost_unknown"
	ReasonLatencyUnknown ident.Code = "latency_unknown"
	ReasonTie            ident.Code = "tie"
	ReasonNoCandidates   ident.Code = "no_candidates"
)

// ComparisonPolicy is S1: hybrid correct over all scheduled tasks, then measured full cost,
// then latency. Memory-only and categories are diagnostics; raw is the one shared comparator.
type ComparisonPolicy struct {
	Primary       string
	TieBreak      []string
	Denominator   int
	Pairs         [][2]store.CellKey
	ConditionalOn []string
}

// DefaultPolicy derives the S1 policy from a sealed answer plan.
func DefaultPolicy(ap answer.AnswerPlan) ComparisonPolicy {
	p := ComparisonPolicy{Primary: "hybrid_correct_over_scheduled", TieBreak: []string{"full_cost_known", "latency_ms"}, Denominator: ap.Suite.Denominator,
		ConditionalOn: append([]string(nil), RequiredGuardrails...)}
	has := map[store.CellKey]bool{}
	for _, t := range ap.Tasks {
		has[t.Cell] = true
	}
	raw := store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
	var hyb []store.CellKey
	for _, x := range []store.Extractor{store.ExtTerra, store.ExtLuna} {
		h := store.CellKey{Arm: store.ArmHybrid, Extractor: x}
		if has[h] {
			hyb = append(hyb, h)
		}
	}
	for i := range hyb {
		for j := i + 1; j < len(hyb); j++ {
			p.Pairs = append(p.Pairs, [2]store.CellKey{hyb[i], hyb[j]})
		}
	}
	for _, h := range hyb {
		if has[raw] {
			p.Pairs = append(p.Pairs, [2]store.CellKey{h, raw})
		}
		if m := (store.CellKey{Arm: store.ArmMemory, Extractor: h.Extractor}); has[m] {
			p.Pairs = append(p.Pairs, [2]store.CellKey{m, h})
		}
	}
	return p
}

// ID is the content identity of the policy.
func (p ComparisonPolicy) ID() ident.SHA256 {
	b, _ := json.Marshal(p)
	return ident.HashBytes(append([]byte("g3-comparison-policy/1\n"), b...))
}

// AttemptAccount is one attempt with its cost and latency. CostKnown=false means unknown:
// the reserve it holds is UnknownReservePico, never zero.
type AttemptAccount struct {
	ID                 string
	N                  int
	Status             string
	ErrorCode          string
	KnownPico          int64
	CostKnown          bool
	UnknownReservePico int64
	LatencyMS          *int64
}

// TaskExec is every planned task with its final state and ALL attempts.
type TaskExec struct {
	TaskID   string
	Cell     store.CellKey
	State    answer.TaskState
	Selected *answer.SelectedAnswer
	Attempts []AttemptAccount
}

// StageCost is a shared cost outside the answer calls (extraction, index, retrieval, local
// embed/rerank), charged to the cells it serves. Unknown is a flag, not a zero.
type StageCost struct {
	ID        string
	Stage     string
	Cells     []store.CellKey
	KnownPico int64
	Unknown   bool
	LatencyMS *int64
	InputSHA  ident.SHA256 // hash binding of the allocation to its source report
}

// GuardrailDisposition records the disposition of one guardrail defect class.
type GuardrailDisposition struct {
	ID     string `json:"id"`
	Status string `json:"status"` // closed | open | accepted_risk
	Note   string `json:"note,omitempty"`
}

// ScopeAccount is the budget state of one scope inside the run.db.
type ScopeAccount struct {
	Scope              string `json:"scope"`
	AllocationState    string `json:"allocation_state"`
	Calls              int    `json:"calls"`
	CallsCap           int    `json:"calls_cap"`
	SettledPico        int64  `json:"settled_pico"`
	UnknownReservePico int64  `json:"unknown_reserve_pico"`
	OpenReservePico    int64  `json:"open_reserve_pico"`
	// FundingSource is set only for an Anthropic-funded scope; legacy scopes keep their JSON.
	FundingSource string `json:"funding_source,omitempty"`

	billing rundb.Billing
	funding rundb.ResolvedFunding
}

// ExecutionSnapshot is read-only: built from durable artifacts, no models, keys or globals.
type ExecutionSnapshot struct {
	Plan            answer.AnswerPlan
	Tasks           []TaskExec
	Stage           []StageCost
	Guardrails      []GuardrailDisposition
	Calibration     judge.Calibration
	ExpectedJudgeID ident.SHA256
	Scopes          []ScopeAccount
}

// CoverageRow is a diagnostic only. It never states that an answer is right.
type CoverageRow struct {
	TaskID             string `json:"task_id"`
	Applicable         bool   `json:"applicable"`
	BytesCovered       int    `json:"bytes_covered"`
	BytesRequired      int    `json:"bytes_required"`
	CompleteGroup      bool   `json:"complete_group"`
	CitedBytesCovered  int    `json:"cited_bytes_covered"`
	CitedCompleteGroup bool   `json:"cited_complete_group"`
}

// CoverageSummary sums the rows of one cell.
type CoverageSummary struct {
	Applicable     int `json:"applicable"`
	NotApplicable  int `json:"not_applicable"`
	CompleteGroups int `json:"complete_groups"`
	BytesCovered   int `json:"bytes_covered"`
	BytesRequired  int `json:"bytes_required"`
}

// CellRow separates the answer side from the judge side; the two are never merged.
type CellRow struct {
	Name              string          `json:"name"`
	Cell              store.CellKey   `json:"cell"`
	Scheduled         int             `json:"scheduled"`
	Attempted         int             `json:"attempted"`
	Valid             int             `json:"valid"`
	Abstentions       int             `json:"abstentions"`
	Eligible          int             `json:"judge_eligible"`
	AnswerFailed      int             `json:"answer_failed"`
	AnswerUnknown     int             `json:"answer_unknown"`
	AnswerUnrun       int             `json:"answer_unrun"`
	RetrievalFailed   int             `json:"retrieval_failed"`
	BudgetStopped     int             `json:"budget_stopped"`
	JudgeYes          int             `json:"judge_yes"`
	JudgeNo           int             `json:"judge_no"`
	JudgeUnparsed     int             `json:"judge_unparsed"`
	JudgeFailed       int             `json:"judge_failed"`
	JudgeUnknown      int             `json:"judge_unknown"`
	JudgeUnrun        int             `json:"judge_unrun"`
	JudgeBudget       int             `json:"judge_budget_blocked"`
	Correct           int             `json:"correct"`
	CorrectLow        int             `json:"correct_low"`
	CorrectHigh       int             `json:"correct_high"`
	CorrectOverJudged *float64        `json:"correct_over_judged,omitempty"`
	FullCostKnownPico int64           `json:"full_cost_known_pico"`
	UnknownReservePic int64           `json:"unknown_reserve_pico"`
	CostUnknown       bool            `json:"cost_unknown"`
	LatencyMS         *int64          `json:"latency_ms"`
	Coverage          CoverageSummary `json:"coverage"`
}

// PairRow is a paired comparison by question: missing means one side has no yes/no.
type PairRow struct {
	A       store.CellKey `json:"a"`
	B       store.CellKey `json:"b"`
	Wins    int           `json:"wins"`
	Losses  int           `json:"losses"`
	Ties    int           `json:"ties"`
	Missing int           `json:"missing"`
}

// Selection is the S1 verdict. Base is the choice before the status overlay.
type Selection struct {
	Status        string         `json:"status"` // Chosen|Tie|Inconclusive|Conditional|Exploratory
	Base          string         `json:"base"`
	Calibrated    bool           `json:"calibrated"`
	ConditionalOn []string       `json:"conditional_on"`
	Reason        ident.Code     `json:"reason"`
	Winner        *store.CellKey `json:"winner,omitempty"`
}

// CalibrationSummary is the part of the calibration a report needs.
type CalibrationSummary struct {
	Status        string       `json:"status"`
	GatePassed    bool         `json:"gate_passed"`
	FinalJudge    ident.SHA256 `json:"final_judge"`
	OwnerDecisive int          `json:"owner_decisive"`
	OwnerAgree    int          `json:"owner_agree"`
}

// Report is the comparison. It carries counts, hashes and codes only.
type Report struct {
	PolicyID    ident.SHA256           `json:"policy_id"`
	JudgeID     ident.SHA256           `json:"judge_id"`
	PlanID      ident.SHA256           `json:"plan_id"`
	TotalTasks  int                    `json:"total_tasks"`
	Cells       []CellRow              `json:"cells"`
	Pairs       []PairRow              `json:"pairs"`
	Selection   Selection              `json:"selection"`
	Guardrails  []GuardrailDisposition `json:"guardrails"`
	Calibration CalibrationSummary     `json:"calibration"`
	Scopes      []ScopeAccount         `json:"scopes"`
	// Attribution appears when a stage is funded from the Anthropic ledger: total_attributed is
	// the sum of all metered stages, charged_to_g3_budget only the g3-openai part.
	Attribution *rundb.Attribution `json:"attribution,omitempty"`
}
