package model

import (
	"strings"
	"time"
	"unicode/utf8"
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
			return ErrInvalid
		}
	}
	if s.Memory != nil {
		anchors++
		if s.Memory.Kind != RefBelief || s.Memory.Validate() != nil {
			return ErrInvalid
		}
	}
	if anchors > 1 {
		return ErrInvalid
	}
	if p := s.WorkspacePrefix; p != "" && (!strings.HasPrefix(p, "/") || len(p) > 4096 || !utf8.ValidString(p) || strings.ContainsRune(p, 0)) {
		return ErrInvalid
	}
	return nil
}

func validateSourceRange(from, until *time.Time) error {
	if from != nil && until != nil && !from.Before(*until) {
		return ErrInvalid
	}
	return nil
}

func ValidSourceTier(tier string) bool {
	return tier == "" || tier == "all" || tier == "short" || tier == "long"
}

func (q SearchQuery) Validate() error {
	if !ValidSourceTier(q.Tier) || (q.Order != "" && q.Order != "oldest" && q.Order != "newest") {
		return ErrInvalid
	}
	if q.SpaceID == "" || len(q.Text) > 4096 || !utf8.ValidString(q.Text) || len(strings.Fields(q.Text)) == 0 || len(strings.Fields(q.Text)) > 32 || q.Limit < 0 || q.Limit > 100 {
		return ErrInvalid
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
	if r.SpaceID == "" || !r.Scope.HasAnchor() || r.Limit < 0 || r.Limit > 100 || r.MaxBytes < 0 || r.MaxBytes > 65536 {
		return ErrInvalid
	}
	if err := r.Scope.Validate(); err != nil {
		return err
	}
	switch r.Order {
	case "":
		if r.Before != nil {
			return ErrInvalid
		}
	case "session_back", "branch_back":
		if r.Scope.ConversationID == "" || r.Scope.WorkspacePrefix != "" || r.From != nil || r.Until != nil || r.Provider != "" || r.Role != "" {
			return ErrInvalid
		}
		if r.Before != nil && (r.Before.EventID == "" || r.Before.Revision < 1) {
			return ErrInvalid
		}
	default:
		return ErrInvalid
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

func (r SourceAroundRequest) Validate() error {
	if r.Span != nil {
		if r.Ref.EventID != "" || r.Ref.Revision != 0 || r.Span.ValidateShape() != nil {
			return ErrInvalid
		}
	} else if r.Ref.EventID == "" || r.Ref.Revision <= 0 {
		return ErrInvalid
	}
	if r.Before < 0 || r.After < 0 || r.Before > 50 || r.After > 50 || r.Before+r.After > 50 || r.MaxBytes < 0 || r.MaxBytes > 65536 {
		return ErrInvalid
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
