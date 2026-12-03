package model

import (
	"strings"
	"time"
	"unicode/utf8"
)

type TaskStatus string

const (
	TaskCreated         TaskStatus = "created"
	TaskReopened        TaskStatus = "reopened"
	TaskCompleted       TaskStatus = "completed"
	TaskCancelled       TaskStatus = "cancelled"
	TaskRetired         TaskStatus = "retired"
	TaskArchivedUnknown TaskStatus = "archived_unknown" // migration only
)

func (s TaskStatus) BeliefStatus() string {
	switch s {
	case TaskCreated, TaskReopened:
		return StatusActive
	case TaskCompleted:
		return StatusCompleted
	case TaskCancelled, TaskRetired, TaskArchivedUnknown:
		return StatusArchived
	}
	return ""
}

type TaskSourceState string

const (
	TaskSourcePending     TaskSourceState = "pending"
	TaskSourceVerified    TaskSourceState = "verified"
	TaskSourceUnconfirmed TaskSourceState = "unconfirmed"
)

const (
	TaskSourceRef           = "ref"
	TaskSourceOwnerTurn     = "owner_turn"
	TaskSourceAssistantTurn = "assistant_turn"
)

var (
	ErrTaskSourceRequired     = &taskRule{ErrInvalid, "creating a task or changing its status requires transition_source: choose owner_turn, assistant_turn, or an exact source ref"}
	ErrTaskTurnUnavailable    = &taskRule{ErrInvalid, "turn_unavailable"}
	ErrTaskOwnerMessageAbsent = &taskRule{ErrInvalid, "owner_message_absent"}
)

type TaskConversationKey struct {
	SpaceID    string `json:"space_id"`
	Provider   string `json:"provider"`
	Origin     string `json:"origin"`
	ExternalID string `json:"external_id"`
}

type TaskDecisionLocation struct {
	Conversation TaskConversationKey `json:"conversation"`
	TurnID       string              `json:"turn_id"`
}

// TaskSourceChoice is what an agent can select. The host supplies the current-turn address.
type TaskSourceChoice struct {
	Kind  string     `json:"kind"`
	Ref   *SourceRef `json:"ref,omitempty"`
	Quote string     `json:"quote,omitempty"`
	Span  *SpanRef   `json:"span,omitempty"`
}

func (s TaskSourceChoice) Validate() error {
	if len(s.Quote) > MaxStatementBytes || !utf8.ValidString(s.Quote) {
		return InvalidField("quote must be valid UTF-8 within 65536 bytes")
	}
	switch s.Kind {
	case TaskSourceRef:
		if s.Ref == nil || s.Ref.EventID == "" || s.Ref.Revision <= 0 {
			return InvalidField("ref requires event_id and a positive revision")
		}
		if s.Quote == "" && s.Span == nil {
			return nil
		}
		if s.Span == nil || s.Span.ValidateShape() != nil ||
			s.Span.EventID != s.Ref.EventID || s.Span.Revision != s.Ref.Revision ||
			s.Quote == "" || len(s.Quote) != s.Span.End-s.Span.Start {
			return InvalidField("the quote and span must select the same revision as ref and cover exactly the quoted bytes")
		}
	case TaskSourceOwnerTurn:
		if s.Ref != nil || s.Span != nil {
			return InvalidField("owner_turn takes a quotation and omits ref and span")
		}
	case TaskSourceAssistantTurn:
		if s.Ref != nil || s.Span != nil || s.Quote != "" {
			return InvalidField("assistant_turn omits ref, span and quote")
		}
	default:
		return InvalidField("source kind must be ref, owner_turn or assistant_turn")
	}
	return nil
}

type TaskJournalSource struct {
	Conversation    TaskConversationKey `json:"conversation"`
	TurnID          string              `json:"turn_id"`
	EventExternalID string              `json:"event_external_id,omitempty"`
}

type TaskTransitionWrite struct {
	TaskStatus TaskStatus            `json:"task_status"`
	Decision   *TaskDecisionLocation `json:"decision,omitempty"`
	Source     TaskSourceChoice      `json:"source"`
	Journal    *TaskJournalSource    `json:"journal,omitempty"`
}

func (t TaskTransitionWrite) validate(w BeliefWrite) error {
	if !TaskKind(w.RecordKind) || w.Note == nil || t.TaskStatus.BeliefStatus() != w.Status || t.TaskStatus == TaskArchivedUnknown {
		return ErrInvalid
	}
	if err := t.Source.Validate(); err != nil {
		return err
	}
	if t.TaskStatus == TaskReopened && strings.TrimSpace(w.Reason) == "" {
		return ErrInvalid
	}
	if t.Decision != nil && (t.Decision.Conversation.SpaceID != w.SpaceID ||
		t.Decision.Conversation.Provider == "" || t.Decision.Conversation.Origin == "" ||
		t.Decision.Conversation.ExternalID == "" || t.Decision.TurnID == "") {
		return ErrInvalid
	}
	if t.Source.Kind == TaskSourceRef {
		if t.Journal != nil {
			return ErrInvalid
		}
		return nil
	}
	if t.Journal == nil || t.Decision == nil || t.Journal.Conversation != t.Decision.Conversation ||
		t.Journal.Conversation.Provider != "aluna" || t.Journal.TurnID != t.Decision.TurnID {
		return ErrInvalid
	}
	if (t.Journal.EventExternalID != "") != (t.Source.Kind == TaskSourceOwnerTurn) {
		return ErrInvalid
	}
	if t.Source.Kind == TaskSourceAssistantTurn && strings.TrimSpace(w.Reason) == "" {
		return ErrInvalid
	}
	return nil
}

type TaskTransitionReceipt struct {
	Number      int64           `json:"number"`
	TaskStatus  TaskStatus      `json:"task_status"`
	SourceState TaskSourceState `json:"source_state,omitempty"`
}

type TaskTransitionSource struct {
	TaskSourceChoice
	Journal *TaskJournalSource `json:"journal,omitempty"`
	Role    string             `json:"role,omitempty"`
	Author  string             `json:"author,omitempty"`
}

type TaskTransition struct {
	TaskTransitionReceipt
	Ref                    MemoryRef              `json:"ref"`
	PreviousStatus         TaskStatus             `json:"previous_status,omitempty"`
	Author                 string                 `json:"author,omitempty"`
	RecordedAt             time.Time              `json:"recorded_at"`
	Reason                 string                 `json:"reason,omitempty"`
	Baseline               bool                   `json:"baseline,omitempty"`
	Decision               *TaskDecisionLocation  `json:"decision,omitempty"`
	DecisionConversationID string                 `json:"decision_conversation_id,omitempty"`
	Source                 *TaskTransitionSource  `json:"source,omitempty"`
	SourceConversationID   string                 `json:"source_conversation_id,omitempty"`
	SourceCorrections      []TaskSourceCorrection `json:"source_corrections,omitempty"`
	SourceVersion          int64                  `json:"source_version,omitempty"`
	SourceUnavailable      bool                   `json:"source_unavailable,omitempty"`
}

type TaskHistoryRequest struct {
	SpaceID string `json:"space_id"`
	TaskID  string `json:"task_id"`
	Before  int64  `json:"before,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

func (r TaskHistoryRequest) Validate() error {
	if r.SpaceID == "" || r.TaskID == "" || r.Before < 0 || r.Limit < 0 || r.Limit > 100 {
		return &taskRule{ErrInvalid, "provide space_id and task_id, a nonnegative before, and a limit of 0 to 100"}
	}
	return nil
}

type TaskHistoryPage struct {
	Task            MemoryRef        `json:"task"`
	TaskStatus      TaskStatus       `json:"task_status"`
	TransitionCount int64            `json:"transition_count"`
	Transitions     []TaskTransition `json:"transitions"`
	NextBefore      int64            `json:"next_before,omitempty"`
}

const (
	TaskDecidedHere = "decided_here"
	TaskBasedOn     = "based_on"
)

// Conversation history sorts by recorded time descending, task ID ascending,
// then step number descending. Continue with the returned next_before cursor.
type ConversationTaskHistoryRequest struct {
	SpaceID        string                `json:"space_id"`
	ConversationID string                `json:"conversation_id"`
	Relation       string                `json:"relation,omitempty"`
	CreatedOnly    bool                  `json:"created_only,omitempty"`
	Limit          int                   `json:"limit,omitempty"`
	Before         *TaskTransitionCursor `json:"before,omitempty"`
}

func (r ConversationTaskHistoryRequest) Validate() error {
	if r.SpaceID == "" || r.ConversationID == "" || r.Limit < 0 || r.Limit > 100 {
		return InvalidField("provide space_id, conversation_id and a limit of 0 to 100")
	}
	if r.Relation != "" && r.Relation != TaskDecidedHere && r.Relation != TaskBasedOn {
		return InvalidField("relation must be decided_here, based_on or omitted")
	}
	if r.Before != nil && (r.Before.RecordedAt.IsZero() || r.Before.TaskID == "" || r.Before.Number < 1) {
		return InvalidField("pass the full next_before cursor from the previous page")
	}
	return nil
}

type TaskTransitionCursor struct {
	RecordedAt time.Time `json:"recorded_at"`
	TaskID     string    `json:"task_id"`
	Number     int64     `json:"number"`
}

type ConversationTaskTransition struct {
	TaskTransition
	Relations []string `json:"relations"`
}

type ConversationTaskHistoryPage struct {
	Transitions []ConversationTaskTransition `json:"transitions"`
	Total       int64                        `json:"total"`
	NextBefore  *TaskTransitionCursor        `json:"next_before,omitempty"`
}

// A correction replaces the primary source of an existing step with an exact ref.
type TaskSourceCorrectionRequest struct {
	SpaceID               string           `json:"space_id"`
	TaskID                string           `json:"task_id"`
	Number                int64            `json:"number"`
	ExpectedSourceVersion int64            `json:"expected_source_version"`
	Source                TaskSourceChoice `json:"source"`
	RequestID             string           `json:"request_id"`
	SessionID             string           `json:"session_id"`
}

func (r TaskSourceCorrectionRequest) Validate() error {
	if r.SpaceID == "" || r.TaskID == "" || r.Number < 1 || r.ExpectedSourceVersion < 1 ||
		r.RequestID == "" || len(r.RequestID) > MaxRequestIDBytes || strings.TrimSpace(r.SessionID) == "" || len(r.SessionID) > 256 ||
		r.Source.Kind != TaskSourceRef {
		return InvalidField("provide space_id, task_id, positive number and expected_source_version, request_id and session_id within 256 bytes, and source.kind=ref")
	}
	return r.Source.Validate()
}

type TaskSourceCorrection struct {
	PreviousSourceVersion        int64                 `json:"previous_source_version"`
	PreviousSourceState          TaskSourceState       `json:"previous_source_state"`
	PreviousSource               *TaskTransitionSource `json:"previous_source,omitempty"`
	PreviousSourceConversationID string                `json:"previous_source_conversation_id,omitempty"`
	PreviousSourceUnavailable    bool                  `json:"previous_source_unavailable,omitempty"`
	Author                       string                `json:"author"`
	RecordedAt                   time.Time             `json:"recorded_at"`
}
