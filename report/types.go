// Package report builds the versioned extract report (RFC-014 P2.4a, report v1) from one
// read snapshot. It performs no reads and no file access, and it never carries Statement,
// prompt, output or source text: the snapshot DTOs hold metadata only.
package report

import (
	"time"

	"github.com/YegorMy/minerva/model"
)

// Version is the report_version of every report this package builds.
const Version = 1

// PrecisionAggregates are metadata counts (precision -> count) computed by the storage layer
// inside the same read transaction from the authorized mapping body. No Members or text.
type PrecisionAggregates struct {
	ValidFrom  map[string]int
	OccurredAt map[string]int
}

// InstallView is window installation metadata mapped from model.WindowInstall.
// Install is the install state name, Outcome the window outcome
// it was made for; Complete is true only when every unit is committed.
type InstallView struct {
	Install        string
	Outcome        string
	Complete       bool
	UnitsTotal     int
	UnitsCommitted int
}

// WindowSnapshot is one window of the job.
type WindowSnapshot struct {
	Work             model.WorkRecord // ConversationID, WindowKey, WorkKey, ConfigID: identity of every row
	Outcome          model.WindowOutcome
	Install          *InstallView
	Items            ItemCounts // item counts of the mapping body, never the dispositions themselves
	Evidence         EvidenceOutcomes
	Precision        *PrecisionAggregates // nil when the body is unavailable or denied: a hole, never a zero distribution
	TransportRetries int                  // admitted second attempts after a first transport-unknown
}

// SourceHole is a conversation- or work-level status that is not ok.
type SourceHole struct {
	ConversationID string
	WorkKey        string // "" when no work was ever created
	Status         model.ReadStatus
	Reason         model.ReasonCode
}

// JobSnapshot is everything the report needs, read in ONE authorized read transaction.
type JobSnapshot struct {
	SchemaVersion int // store schema version at the time of the snapshot
	Job           model.JobRecord
	Windows       []WindowSnapshot
	Sources       []SourceHole
	Unstarted     []UnstartedWindow // planned (observed) windows that have no work yet
	Ledger        model.LedgerTotals
}

// ReportMeta is the caller-supplied part of a report.
type ReportMeta struct {
	Command        string
	GeneratedAt    time.Time
	DeclaredFreeze *string // JSON object text; nil (resume without a stored freeze): absent, never guessed
}

// UnstartedWindow is a window of the job's observed plan that has no work row: it was never
// created, so it can only be a hole. WorkKey is derived from the plan and the job's config.
type UnstartedWindow struct {
	ConversationID string
	WindowKey      string
	WorkKey        string
}
