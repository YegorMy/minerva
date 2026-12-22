// Package model defines provider- and storage-independent Minerva records.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrNotFound = errors.New("record not found")
	ErrDenied   = errors.New("permission denied")
	ErrConflict = errors.New("revision conflict")
	ErrDeleted  = errors.New("content deleted")
	ErrInvalid  = errors.New("invalid input")
	// ErrAmbiguous means a selector matched more than one distinct source version.
	ErrAmbiguous = errors.New("ambiguous reference")
)

// Auth is constructed by trusted application bootstrapping, never imported data.
// The local CLI uses Owner=true. Embedded clients may only receive scoped Auth.
type Auth struct {
	Principal string
	Owner     bool
	Spaces    []string
	Writable  bool
	// Areas limits memory reads to the listed areas: the key is an area ID, the
	// value says whether its sub-areas are open too. nil means no limit; an empty
	// map shows nothing.
	Areas map[string]bool
}

// ParseAreas reads "ID,ID/*": a bare ID opens that area only, ID/* opens its
// sub-areas too. An empty string is an empty set, not "no limit".
func ParseAreas(s string) (map[string]bool, error) {
	out := map[string]bool{}
	if s == "" {
		return out, nil
	}
	for _, item := range strings.Split(s, ",") {
		id, nested := strings.CutSuffix(item, "/*")
		if id == "" {
			return nil, ErrInvalid
		}
		out[id] = out[id] || nested
	}
	return out, nil
}

type Conversation struct {
	ID         string `json:"id"`
	SpaceID    string `json:"space_id"`
	Provider   string `json:"provider"`
	Origin     string `json:"origin"`
	ExternalID string `json:"external_id"`
	Title      string `json:"title"`
	ParentID   string `json:"parent_id,omitempty"`
	// ActiveLeafEventID is the provider-selected leaf event of a branching
	// conversation, mapped to Minerva's event identity; empty when unknown.
	ActiveLeafEventID string `json:"active_leaf_event_id,omitempty"`
	// Workspace is where the session ran (agent transcripts only); nil when unknown.
	Workspace *Workspace `json:"workspace,omitempty"`
}

// Workspace is the working directory of an agent session and the git repository
// it belonged to on the importing machine. RepoRoot/Repo/RelPath are empty when
// the directory or a .git ancestor did not exist at import time. It is a soft
// hint for retrieval and attribution, not an identity.
type Workspace struct {
	CWD        string `json:"cwd"`
	RepoRoot   string `json:"repo_root,omitempty"`
	Repo       string `json:"repo,omitempty"`     // base name of RepoRoot
	RelPath    string `json:"rel_path,omitempty"` // CWD relative to RepoRoot; empty at the root
	CWDChanged bool   `json:"cwd_changed,omitempty"`
}

// IndexablePartKind reports whether parts of this kind carry canonical text that lexical search
// and the evidence projector index. audio_transcription (ChatGPT adapter v2) counts like text.
func IndexablePartKind(kind string) bool {
	return kind == "text" || kind == "tool_result" || kind == "audio_transcription"
}

type Part struct {
	SourceID string          `json:"source_part_id,omitempty"`
	Kind     string          `json:"kind"`
	Text     string          `json:"text,omitempty"`
	CallID   string          `json:"call_id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
}

type Event struct {
	ID             string     `json:"id"`
	ConversationID string     `json:"conversation_id"`
	ExternalID     string     `json:"external_id"`
	ParentID       string     `json:"parent_id,omitempty"`
	Revision       int64      `json:"revision"`
	Ordinal        int64      `json:"ordinal"`
	Role           string     `json:"role"`
	Kind           string     `json:"kind"`
	OccurredAt     *time.Time `json:"occurred_at,omitempty"`
	// SourceTime is the honest time the source states for the event, with precision and origin.
	// An instant SourceTime equals OccurredAt; a day SourceTime leaves OccurredAt nil.
	SourceTime *SourceTime     `json:"source_time,omitempty"`
	RecordedAt time.Time       `json:"recorded_at"`
	Parts      []Part          `json:"parts"`
	Author     *Author         `json:"author,omitempty"`
	Raw        json.RawMessage `json:"raw,omitempty"`
	ArtifactID string          `json:"artifact_id"`
	Locator    string          `json:"locator"`
}

// Author names the voice of an agent message in an Aluna side conversation.
type Author struct {
	Participant string `json:"participant"`
	Engine      string `json:"engine"`
	Model       string `json:"model"`
}

type SourceRef struct {
	EventID  string `json:"event_id"`
	Revision int64  `json:"revision"`
}

// Memory is the frozen v4 body decoded by the legacy store upgrader. New writes use BeliefWrite.
type Memory struct {
	ID         string      `json:"id"`
	SpaceID    string      `json:"space_id"`
	Revision   int64       `json:"revision"`
	Kind       string      `json:"kind"`
	Status     string      `json:"status"`
	Statement  string      `json:"statement"`
	Refs       []SourceRef `json:"source_refs"`
	Author     string      `json:"author"`
	Reason     string      `json:"reason,omitempty"`
	RecordedAt time.Time   `json:"recorded_at"`
}

type SearchQuery struct {
	Order    string      `json:"order,omitempty"`
	Tier     string      `json:"tier,omitempty"`
	Text     string      `json:"text"`
	SpaceID  string      `json:"space_id"`
	Provider string      `json:"provider,omitempty"`
	Role     string      `json:"role,omitempty"`
	Limit    int         `json:"limit,omitempty"`
	Scope    SourceScope `json:"scope,omitempty"`
	From     *time.Time  `json:"from,omitempty"`
	Until    *time.Time  `json:"until,omitempty"`

	Calendar *time.Location `json:"-"` // Calendar for day-precision sources when a bound was a local date.
}

type Hit struct {
	Tier           string      `json:"tier,omitempty"`
	Ref            SourceRef   `json:"ref"`
	ConversationID string      `json:"conversation_id"`
	Title          string      `json:"title"`
	Role           string      `json:"role"`
	Excerpt        string      `json:"excerpt"`
	Representation string      `json:"representation"`
	Score          float64     `json:"score"`
	OccurredAt     *time.Time  `json:"occurred_at,omitempty"`
	SourceTime     *SourceTime `json:"source_time,omitempty"`
	Span           *SpanRef    `json:"span,omitempty"`
	Author         *Author     `json:"author,omitempty"`
}

type SearchPage struct {
	Tier               string `json:"tier,omitempty"`
	Status             string `json:"status"`
	Results            []Hit  `json:"results"`
	Truncated          bool   `json:"truncated"`
	Route              string `json:"route"`
	ScopeConversations int    `json:"scope_conversations,omitempty"`
}

// Sync modes select the amount of work for one explicitly requested pass.
type SyncMode string

const (
	SyncManual SyncMode = "manual"
	SyncPoll   SyncMode = "poll"
	SyncVerify SyncMode = "verify"
)

func (m SyncMode) Valid() bool {
	return m == SyncManual || m == SyncPoll || m == SyncVerify
}

type SyncOptions struct {
	Mode             SyncMode
	MainSessionsOnly bool
	// OnInput observes per-file sync outcomes, keyed by opaque input ID.
	OnInput func(id, state, reason string) `json:"-"`
}

type SyncFiles struct {
	CatchingUp           int   `json:"catching_up,omitempty"`
	DeletedPrefixChanged int   `json:"deleted_prefix_changed,omitempty"`
	Appended             int   `json:"appended,omitempty"`
	Replayed             int   `json:"replayed,omitempty"`
	JSONLBytes           int64 `json:"jsonl_captured_bytes,omitempty"`
	ExcludedSubagents    int   `json:"excluded_subagents,omitempty"`
	Unclassified         int   `json:"unclassified,omitempty"`
	Deferred             int   `json:"deferred_large,omitempty"`
	Selected             int   `json:"selected"`
	Skipped              int   `json:"skipped_by_stat"`
	Verified             int   `json:"content_verified"`
	Imported             int   `json:"imported"`
	Failed               int   `json:"failed"`
}

type ImportReceipt struct {
	Files        *SyncFiles    `json:"files,omitempty"`
	TextCoverage *TextCoverage `json:"text_coverage,omitempty"`
	RunID        string        `json:"run_id"`
	Status       string        `json:"status"`
	Provider     string        `json:"provider"`
	Created      int           `json:"created"`
	Revised      int           `json:"revised"`
	Unchanged    int           `json:"unchanged"`
	Warnings     int           `json:"warnings"`
}

// ImportRecoveryReceipt records an explicit operator acknowledgement of a full
// replay of an interrupted import. The original run keeps its partial counters.
type ImportRecoveryReceipt struct {
	RunID          string `json:"run_id"`
	CompletedRunID string `json:"completed_run_id"`
	SpaceID        string `json:"space_id"`
	Provider       string `json:"provider"`
	Origin         string `json:"origin"`
	Fingerprint    string `json:"fingerprint"`
	Status         string `json:"status"`
	Newly          bool   `json:"newly"`
}

// SpanRef addresses an exact quote: a half-open UTF-8 byte range of one
// immutable Part.Text of one event revision. It is not a chunk and never
// addresses the joined search string.
type SpanRef struct {
	EventID   string `json:"event_id"`
	Revision  int64  `json:"revision"`
	PartIndex int    `json:"part_index"`
	Start     int    `json:"utf8_start"`
	End       int    `json:"utf8_end"`
	// PartSHA256 is the optional hex SHA-256 of the whole Part.Text, for diagnostics.
	PartSHA256 string `json:"part_sha256,omitempty"`
}

// ValidateShape checks what can be known without the stored event.
func (r SpanRef) ValidateShape() error {
	if r.EventID == "" || r.Revision <= 0 || r.PartIndex < 0 || r.Start < 0 || r.End <= r.Start {
		return fmt.Errorf("malformed span: %w", ErrInvalid)
	}
	return nil
}

// Extract validates the range against the parts of the referenced revision and
// returns the exact substring. Offsets are bytes of Part.Text on rune boundaries.
func (r SpanRef) Extract(parts []Part) (string, error) {
	if err := r.ValidateShape(); err != nil {
		return "", err
	}
	if r.PartIndex >= len(parts) {
		return "", fmt.Errorf("span part does not exist: %w", ErrInvalid)
	}
	text := parts[r.PartIndex].Text
	if r.End > len(text) {
		return "", fmt.Errorf("span exceeds part text: %w", ErrInvalid)
	}
	if !utf8.RuneStart(text[r.Start]) || (r.End < len(text) && !utf8.RuneStart(text[r.End])) {
		return "", fmt.Errorf("span is not on rune boundaries: %w", ErrInvalid)
	}
	if r.PartSHA256 != "" {
		sum := sha256.Sum256([]byte(text))
		if hex.EncodeToString(sum[:]) != r.PartSHA256 {
			return "", fmt.Errorf("part digest mismatch: %w", ErrInvalid)
		}
	}
	return text[r.Start:r.End], nil
}

// EvidenceRef is a discriminated union: exactly one of Event (a mention of the
// whole event, never promoted to a span by guessing) or Span (an exact quote).
type EvidenceRef struct {
	Event *SourceRef `json:"event,omitempty"`
	Span  *SpanRef   `json:"span,omitempty"`
}

func (e EvidenceRef) Validate() error {
	if (e.Event == nil) == (e.Span == nil) {
		return fmt.Errorf("evidence needs exactly one of event or span: %w", ErrInvalid)
	}
	if e.Event != nil && (e.Event.EventID == "" || e.Event.Revision < 0) {
		return fmt.Errorf("malformed event reference: %w", ErrInvalid)
	}
	if e.Span != nil {
		return e.Span.ValidateShape()
	}
	return nil
}

// EventRef is an event with its current revision and part count.
type EventRef struct {
	EventID  string `json:"event_id"`
	Revision int64  `json:"revision"`
	Parts    int    `json:"parts"`
}

// LookupKey names an imported event by provider keys, as the importer saw them.
type LookupKey struct {
	Provider               string `json:"provider"`
	Origin                 string `json:"origin"`
	Space                  string `json:"space"`
	ConversationExternalID string `json:"conversation_external_id"`
	EventExternalID        string `json:"event_external_id"`
}

// OccurrenceSelector picks one archived occurrence of an event: the artifact by
// its content digest (lowercase hex SHA-256, as stored) and the exact locator
// "<snapshot file>#<adapter locator>". Import-run selection is not supported.
type OccurrenceSelector struct {
	ArtifactSHA256 string `json:"artifact_sha256"`
	Locator        string `json:"locator"`
}

// SpanQuote is an opened span with enough context to cite it.
type SpanQuote struct {
	Ref        SpanRef    `json:"ref"`
	Text       string     `json:"text"`
	Role       string     `json:"role"`
	Author     *Author    `json:"author,omitempty"`
	OccurredAt *time.Time `json:"occurred_at,omitempty"`
	// SourceTime is the time the source states when it is not an instant (day, not_after).
	SourceTime     *SourceTime `json:"source_time,omitempty"`
	ConversationID string      `json:"conversation_id"`
	ContextID      string      `json:"context_id,omitempty"`
	Workspace      *Workspace  `json:"workspace,omitempty"`
}

const (
	ContextRoot         = "root"
	ContextConversation = "conversation"
)

// Context is a minimal place evidence belongs to: the store root or an
// imported conversation.
type Context struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	Label            string `json:"label"`
	ExternalProvider string `json:"external_provider,omitempty"`
	ExternalKey      string `json:"external_key,omitempty"`
}
