package model

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"

	"github.com/YegorMy/minerva/runner"
)

// JobQueue is an operational snapshot. Eligibility means no attempt or selected
// result in the current work epoch; source freshness and result quality are not checked.
type JobQueue struct {
	JobID           string       `json:"job_id"`
	SpaceID         string       `json:"space_id"`
	LedgerID        string       `json:"ledger_id"`
	WorkWindows     int64        `json:"work_windows"`
	EligibleWindows int64        `json:"eligible_windows"`
	Ledger          LedgerTotals `json:"ledger"`
}

// SelectedOutput is the model-level envelope of a selected output; the extraction layer
// decodes and validates Bytes (storage never imports extraction).
type SelectedOutput struct {
	WorkEpoch
	AttemptID, OutputSHA256, SchemaVersion string
	Bytes                                  []byte
}

// Verify checks that Bytes hash to OutputSHA256.
func (s SelectedOutput) Verify() error {
	sum := sha256.Sum256(s.Bytes)
	if err := s.WorkEpoch.Validate(); err != nil {
		return err
	}
	if hex.EncodeToString(sum[:]) != s.OutputSHA256 {
		return invalid("selected output: bytes do not match the output sha")
	}
	return nil
}

// JobSpec asks the store for a job: one `extract run`.
type JobSpec struct {
	SpaceID, Principal string
	Config             ExtractionConfig
	ConfigID           string
	Scope              []string // conversation ids in scope; sorted by the store
	LedgerID           string
	PriceTableID       string
	Budget             BudgetLimits
	ApplyEnabled       bool // replacement policy flag; not part of ConfigID
}

// Validate checks that the ids agree with the config and the budget is usable.
func (j JobSpec) Validate() error {
	if j.SpaceID == "" || j.Principal == "" || j.LedgerID == "" {
		return invalid("job spec: space, principal and ledger id are required")
	}
	if err := j.Config.Validate(); err != nil {
		return err
	}
	if j.ConfigID != j.Config.ID() {
		return invalid("job spec: config id does not match the config")
	}
	if err := j.Budget.Validate(); err != nil {
		return err
	}
	if j.Budget.Mode == BudgetMetered && j.PriceTableID == "" {
		return invalid("job spec: metered budget needs a price table id")
	}
	return nil
}

// JobRecord is a stored job shell.
type JobRecord struct {
	ID string
	JobSpec
	State          string
	LeaseOwner     string
	LeaseExpiresAt time.Time
	CreatedAt      time.Time
}

// WorkSpec asks the store for a work (coalesced by WorkKey).
type WorkSpec struct {
	WorkKey        string
	SpaceID        string
	Principal      string
	ConversationID string
	WindowKey      WindowKey
	ConfigID       string
	Ordinal        int
}

// Validate checks that WorkKey is the derivation of the other fields.
func (w WorkSpec) Validate() error {
	if w.WorkKey != WorkKey(w.SpaceID, w.Principal, w.ConversationID, w.WindowKey, w.ConfigID) {
		return invalid("work spec: work key does not match space, principal, conversation, window and config")
	}
	return nil
}

// WorkRecord is a stored work with its current epoch state.
type WorkRecord struct {
	WorkSpec
	CurrentEpoch int64
	State        WorkState
	Reason       ReasonCode
	SetID        string
}

// AdmitRequest asks for admission, reservation, attempt intent and claim in one transaction.
type AdmitRequest struct {
	WorkEpoch
	AttemptID      string
	Fingerprint    string // runner fingerprint, audited and compared on resume
	ReservePicoUSD int64
	Guard          JobGuard
}

// ClaimToken is the dispatch fence: extraction_epochs.claim_seq, monotonic per epoch. It
// authorizes Finish/Select of one (WorkKey, Epoch) and nothing else.
type ClaimToken int64

// AttemptRecord is one dispatch.
type AttemptRecord struct {
	ID    string
	JobID string
	WorkEpoch
	N           int
	Fingerprint string
	Status      string // intent|queued|started|ok|failed|cancelled|unknown
	ErrorCode   string
	OutputSHA   string
	Accepted    bool
	Disposition string
	Usage       runner.Usage
}

// Claim is the result of AdmitAndClaimFenced.
type Claim struct {
	Attempt AttemptRecord
	Token   ClaimToken
}

// AttemptResult settles an attempt.
type AttemptResult struct {
	AttemptID string
	Status    string // ok|failed|cancelled|unknown
	ErrorCode string
	OutputSHA string
	Usage     runner.Usage
	Cost      *int64 // metered pico USD when known
}

// ArtifactRoot links an artifact to the thing that authorizes reading it.
type ArtifactRoot struct {
	Kind string // epoch|attempt|apply|manifest|source_event
	ID   string
}

// ArtifactBlob is an immutable, content-addressed derived body (output, plan, guard, manifest).
type ArtifactBlob struct {
	SHA256, SpaceID, Principal, Kind string
	Body                             []byte
	// SourceDeps is the FULL conjunctive (AND) set of source dependencies; deleting any one
	// tombstones the body and reading checks every one.
	SourceDeps []ArtifactRoot
}

type sourceDepsInput struct {
	Deps []ArtifactRoot `json:"deps"`
}

// SourceDepsSHA256 is the digest of the sorted dependency set ("artifact-source-deps/1").
func (a ArtifactBlob) SourceDepsSHA256() string {
	d := make([]ArtifactRoot, len(a.SourceDeps))
	copy(d, a.SourceDeps)
	sort.Slice(d, func(i, j int) bool {
		if d[i].Kind != d[j].Kind {
			return d[i].Kind < d[j].Kind
		}
		return d[i].ID < d[j].ID
	})
	type root struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}
	rs := make([]root, 0, len(d))
	for _, r := range d {
		rs = append(rs, root{r.Kind, r.ID})
	}
	return domainDigest("artifact-source-deps/1", struct {
		Deps []root `json:"deps"`
	}{rs})
}
