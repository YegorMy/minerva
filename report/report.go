package report

import (
	"encoding/json"
	"errors"
)

// Report is the report_version 1 document. Every map is keyed by a reason, class or
// precision name; JSON encoding sorts the keys, so equal snapshots encode identically.
type Report struct {
	ReportVersion int          `json:"report_version"`
	Command       string       `json:"command"`
	GeneratedAt   string       `json:"generated_at"`
	Status        string       `json:"status"` // ok | holes
	Identities    Identities   `json:"identities"`
	Scope         Scope        `json:"scope"`
	Windows       []WindowRow  `json:"windows"`
	Counts        Counts       `json:"counts"`
	Ledger        LedgerReport `json:"ledger"`
	Holes         []Hole       `json:"holes"`
}

// Versions are the pinned component versions of the extraction config.
type Versions struct {
	Config           string `json:"config"`
	OutputSchema     string `json:"output_schema"`
	Segmentation     string `json:"segmentation_spec"`
	WireFormat       string `json:"wire_format"`
	VisibleParts     string `json:"visible_parts"`
	Mapping          string `json:"mapping"`
	Resolver         string `json:"resolver"`
	ApplyPolicy      string `json:"apply_policy"`
	TimePolicy       string `json:"time_policy"`
	SegmentBytes     int    `json:"segment_bytes"`
	RunnerAdapterVer string `json:"runner_adapter"`
}

// Identities are the pins of the run. Freeze is declared metadata, not a verified assertion.
type Identities struct {
	JobID             string          `json:"job_id"`
	LedgerID          string          `json:"ledger_id"`
	ConfigID          string          `json:"config_id"`
	MapperID          string          `json:"mapper_id"`
	PriceTableID      string          `json:"price_table_id"`
	RunnerProfileID   string          `json:"runner_profile_id"`
	PromptSHA256      string          `json:"prompt_sha256"`
	SchemaSHA256      string          `json:"schema_sha256"`
	Versions          Versions        `json:"versions"`
	TimeBindingSHA256 string          `json:"time_binding_sha256"`
	SourceNamespace   string          `json:"source_namespace"`
	UserVersion       int             `json:"user_version"`
	Freeze            json.RawMessage `json:"freeze,omitempty"`
}

// Scope is what the job covers.
type Scope struct {
	Space         string   `json:"space"`
	Conversations []string `json:"conversations"`
	ScopeSHA256   string   `json:"scope_sha256"`
	Windows       int      `json:"windows"`
}

// WindowRow is one window with stable references.
type WindowRow struct {
	WorkKey        string `json:"work_key"`
	ConversationID string `json:"conversation_id"`
	WindowKey      string `json:"window_key"`
	Epoch          int64  `json:"epoch"`
	Class          string `json:"class"`
	Install        string `json:"install,omitempty"`
	UnitsTotal     int    `json:"units_total"`
	UnitsCommitted int    `json:"units_committed"`
	Reason         string `json:"reason,omitempty"`
	Cause          string `json:"cause,omitempty"`
}

// ItemCounts are item-level counts over all windows whose dispositions are known.
type ItemCounts struct {
	Accepted int            `json:"accepted"`
	Rejected int            `json:"rejected"`
	ByReason map[string]int `json:"by_reason"`
	ByCause  map[string]int `json:"by_cause"`
	Notes    map[string]int `json:"notes"`
}

// EvidenceOutcomes are item-level (the resolver may stop at its first failure): accepted
// items resolved their evidence; unresolved ones are split by their original cause.
type EvidenceOutcomes struct {
	Resolved   int            `json:"resolved"`
	Unresolved int            `json:"unresolved"`
	ByCause    map[string]int `json:"by_cause"`
}

// Counts are the aggregate distributions.
type Counts struct {
	ByClass            map[string]int   `json:"by_class"`
	Items              ItemCounts       `json:"items"`
	EvidenceOutcomes   EvidenceOutcomes `json:"evidence_outcomes"`
	ValidFromPrecision map[string]int   `json:"valid_from_precision"`
	OccurredPrecision  map[string]int   `json:"occurred_at_precision"`
	BodyUnavailable    int              `json:"body_unavailable"`
}

// Limits echo the pinned budget.
type Limits struct {
	Mode               string `json:"mode"`
	MaxCalls           *int64 `json:"max_calls,omitempty"`
	MaxMeteredPico     *int64 `json:"max_metered_pico,omitempty"`
	MaxUnknownAttempts *int64 `json:"max_unknown_attempts,omitempty"`
	MaxCallsPerWork    int    `json:"max_calls_per_work"`
}

// LedgerReport states what is known, what is held back and the remaining admission headroom.
// HeadroomPico (metered) is cap - known - open - unknown reserve and HeadroomCalls
// (subscription) is cap - calls, both never below zero; the other one is absent.
type LedgerReport struct {
	SubscriptionCalls int64  `json:"subscription_calls"`
	MeteredPico       int64  `json:"metered_pico"`
	UnknownAttempts   int64  `json:"unknown_attempts"`
	OpenReservePico   int64  `json:"open_reserve_pico"`
	UnknownReserve    int64  `json:"unknown_reserve_pico"`
	Limits            Limits `json:"limits"`
	HeadroomPico      *int64 `json:"headroom_pico,omitempty"`
	HeadroomCalls     *int64 `json:"headroom_calls,omitempty"`
}

// Hole is a window or conversation that is not terminal-ok. Exit code 3 iff there is one.
type Hole struct {
	ConversationID string `json:"conversation_id"`
	WorkKey        string `json:"work_key,omitempty"`
	Class          string `json:"class"`
	Reason         string `json:"reason,omitempty"`
}

// BuildReport is a pure function of the snapshot and the meta.
func BuildReport(s JobSnapshot, m ReportMeta) (Report, error) {
	return Report{}, errors.New("report: not implemented")
}
