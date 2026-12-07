package model

import (
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrSourceFrom          = &taskRule{ErrInvalid, "from must be an RFC3339 timestamp or a YYYY-MM-DD date in the owner's time zone"}
	ErrSourceUntil         = &taskRule{ErrInvalid, "until must be an exclusive RFC3339 timestamp or an inclusive YYYY-MM-DD date in the owner's time zone"}
	ErrSourceAnchorMissing = &taskRule{ErrNotFound, "copy the exact message ref (event_id and revision) from source_search, or the span from search"}
	ErrSourceSpan          = &taskRule{ErrInvalid, "pass the exact span from search, including event_id, revision, part_index and UTF-8 byte offsets, or open the whole message by ref"}
)

// SourceScope narrows source navigation to a conversation, a source message,
// or the conversations supporting an exact belief revision. At most one anchor
// is allowed. WorkspacePrefix is an additional literal CWD path restriction.
type SourceScope struct {
	ConversationID  string     `json:"conversation_id,omitempty"`
	Source          *SourceRef `json:"source,omitempty"`
	Memory          *MemoryRef `json:"memory,omitempty"`
	WorkspacePrefix string     `json:"workspace_prefix,omitempty"`
}

func (s SourceScope) HasAnchor() bool {
	return s.ConversationID != "" || s.Source != nil || s.Memory != nil
}

func (s SourceScope) Validate() error {
	anchors := 0
	if s.ConversationID != "" {
		anchors++
	}
	if s.Source != nil {
		anchors++
		if s.Source.EventID == "" || s.Source.Revision <= 0 {
			return &taskRule{ErrInvalid, "scope.source requires an event_id and a positive revision"}
		}
	}
	if s.Memory != nil {
		anchors++
		if s.Memory.Kind != RefBelief || s.Memory.Validate() != nil {
			return &taskRule{ErrInvalid, "scope.memory requires kind belief, an id and a positive revision"}
		}
	}
	if anchors > 1 {
		return &taskRule{ErrInvalid, "choose only one of scope.conversation_id, scope.source or scope.memory"}
	}
	if p := s.WorkspacePrefix; p != "" && (!strings.HasPrefix(p, "/") || len(p) > 4096 || !utf8.ValidString(p) || strings.ContainsRune(p, 0)) {
		return &taskRule{ErrInvalid, "scope.workspace_prefix must be an absolute UTF-8 path of at most 4096 bytes without NUL characters"}
	}
	return nil
}

func validateSourceRange(from, until *time.Time) error {
	if from != nil && until != nil && !from.Before(*until) {
		return &taskRule{ErrInvalid, "from must precede the exclusive upper bound of until (a YYYY-MM-DD until includes the whole day)"}
	}
	return nil
}

func ValidSourceTier(tier string) bool {
	return tier == "" || tier == "all" || tier == "short" || tier == "long"
}

func (q SearchQuery) Validate() error {
	switch {
	case !ValidSourceTier(q.Tier):
		return &taskRule{ErrInvalid, "tier must be short, long, all or omitted"}
	case q.Order != "" && q.Order != "oldest" && q.Order != "newest":
		return &taskRule{ErrInvalid, "order must be oldest or newest, or omitted for relevance"}
	case q.SpaceID == "":
		return ErrReadSpace
	case len(q.Text) > 4096 || !utf8.ValidString(q.Text) || len(strings.Fields(q.Text)) == 0 || len(strings.Fields(q.Text)) > 32:
		return &taskRule{ErrInvalid, "text must contain 1 to 32 words and at most 4096 UTF-8 bytes"}
	case q.Limit < 0 || q.Limit > 100:
		return &taskRule{ErrInvalid, "limit must be 0 to 100"}
	}
	if err := q.Scope.Validate(); err != nil {
		return err
	}
	return validateSourceRange(q.From, q.Until)
}

type SourceTimelineRequest struct {
	Order    string      `json:"order,omitempty"`
	Before   *SourceRef  `json:"before,omitempty"`
	SpaceID  string      `json:"space_id"`
	Scope    SourceScope `json:"scope,omitempty"`
	Provider string      `json:"provider,omitempty"`
	Role     string      `json:"role,omitempty"`
	From     *time.Time  `json:"from,omitempty"`
	Until    *time.Time  `json:"until,omitempty"`
	Limit    int         `json:"limit,omitempty"`
	MaxBytes int         `json:"max_bytes,omitempty"`

	Calendar *time.Location `json:"-"` // Calendar for day-precision sources when a bound was a local date.
}

func (r SourceTimelineRequest) Validate() error {
	switch {
	case r.SpaceID == "":
		return ErrReadSpace
	case !r.Scope.HasAnchor():
		return &taskRule{ErrInvalid, "provide scope.conversation_id, scope.source or scope.memory for source_timeline"}
	case r.Limit < 0 || r.Limit > 100:
		return &taskRule{ErrInvalid, "limit must be 0 to 100 (0 or omitted uses 20)"}
	case r.MaxBytes < 0 || r.MaxBytes > 65536:
		return errSourceMaxBytes
	}
	if err := r.Scope.Validate(); err != nil {
		return err
	}
	switch r.Order {
	case "":
		if r.Before != nil {
			return &taskRule{ErrInvalid, "before requires order=session_back or branch_back"}
		}
	case "session_back", "branch_back":
		if r.Scope.ConversationID == "" || r.Scope.WorkspacePrefix != "" || r.From != nil || r.Until != nil || r.Provider != "" || r.Role != "" {
			return &taskRule{ErrInvalid, "session_back and branch_back require scope.conversation_id alone. Omit order and before to filter by role, provider, from, until or scope.workspace_prefix"}
		}
		if r.Before != nil && (r.Before.EventID == "" || r.Before.Revision < 1) {
			return &taskRule{ErrInvalid, "before requires an event_id and a positive revision. Use next_before from the previous page"}
		}
	default:
		return &taskRule{ErrInvalid, "omit order for chronological results, or use session_back or branch_back"}
	}
	return validateSourceRange(r.From, r.Until)
}

type SourceAroundRequest struct {
	Ref      SourceRef `json:"ref,omitempty"`
	Span     *SpanRef  `json:"span,omitempty"`
	Before   int       `json:"before,omitempty"`
	After    int       `json:"after,omitempty"`
	MaxBytes int       `json:"max_bytes,omitempty"`
}

var errSourceMaxBytes = &taskRule{ErrInvalid, "max_bytes must be 0 to 65536 (0 or omitted uses 16384)"}

func (r SourceAroundRequest) Validate() error {
	if r.Span != nil {
		if r.Ref.EventID != "" || r.Ref.Revision != 0 {
			return &taskRule{ErrInvalid, "supply only one of ref or span"}
		}
		if r.Span.ValidateShape() != nil {
			return ErrSourceSpan
		}
	} else if r.Ref.EventID == "" || r.Ref.Revision <= 0 {
		return &taskRule{ErrInvalid, "provide ref.event_id and a positive ref.revision from source_search, or a span from search"}
	}
	if r.Before < 0 || r.After < 0 || r.Before > 50 || r.After > 50 || r.Before+r.After > 50 {
		return &taskRule{ErrInvalid, "before and after must each be 0 to 50 with a combined total of at most 50"}
	}
	if r.MaxBytes < 0 || r.MaxBytes > 65536 {
		return errSourceMaxBytes
	}
	return nil
}

// Parts are exact UTF-8 source spans. A clipped last part always sets Truncated.
type SourceText struct {
	Ref        SpanRef `json:"ref"`
	Text       string  `json:"text"`
	TotalBytes int     `json:"total_bytes"`
}

type SourceMessage struct {
	Ref            SourceRef    `json:"ref"`
	ConversationID string       `json:"conversation_id"`
	Role           string       `json:"role"`
	Kind           string       `json:"kind"`
	OccurredAt     *time.Time   `json:"occurred_at,omitempty"`
	SourceTime     *SourceTime  `json:"source_time,omitempty"`
	Parts          []SourceText `json:"parts"`
	TotalParts     int          `json:"total_parts"`
	Truncated      bool         `json:"truncated,omitempty"`
	Author         *Author      `json:"author,omitempty"`
}

type SourcePage struct {
	NextBefore         *SourceRef      `json:"next_before,omitempty"`
	Items              []SourceMessage `json:"items"`
	Truncated          bool            `json:"truncated"`
	TruncationReason   string          `json:"truncation_reason,omitempty"`
	TimePolicy         string          `json:"time_policy,omitempty"`
	ScopeConversations int             `json:"scope_conversations,omitempty"`
	PathStatus         string          `json:"path_status,omitempty"`
	BeforeBoundary     string          `json:"before_boundary,omitempty"`
	AfterBoundary      string          `json:"after_boundary,omitempty"`
}
