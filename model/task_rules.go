package model

import "errors"

// Only static task field rules may travel with an owner error code.
type taskRule struct {
	kind error
	rule string
}

func (e *taskRule) Error() string { return e.kind.Error() + ": " + e.rule }
func (e *taskRule) Unwrap() error { return e.kind }

// Accept fixed field rules. The unexported string type prevents callers outside
// model from passing request strings or raw storage errors as owner-visible text.
type fieldRuleText string

func InvalidField(rule fieldRuleText) error { return &taskRule{ErrInvalid, string(rule)} }

func TaskFieldRule(err error) string {
	var e *taskRule
	if errors.As(err, &e) {
		return e.rule
	}
	return ""
}

var (
	ErrTransitionSourceAction = &taskRule{ErrInvalid, "transition_source applies only when creating a task or changing its status. For update, omit transition_source; use citations to support edited text."}
	ErrRequestReused          = &taskRule{ErrConflict, "choose a new request_id for different arguments"}
	ErrNamedAgent             = &taskRule{ErrInvalid, "a named agent requires mcp --agent NAME"}
	ErrPinSource              = &taskRule{ErrInvalid, "use source.kind=owner_turn with an exact quote on a pinned note create/update; omit citations and transition_source"}
	ErrPinSourcePending       = &taskRule{ErrNotFound, "the current owner message is not available yet; retry in the next turn with an imported citation"}
	ErrPinSourceQuote         = &taskRule{ErrInvalid, "the quote does not match the current owner message; quote its exact words"}
	ErrPinTask                = &taskRule{ErrInvalid, "only non-task memory notes can be pinned; omit pinned on tasks"}
	ErrNoteCitation           = &taskRule{ErrInvalid, "provide exact citations, or create a commitment or plan assigned to self with a named agent"}

	ErrTaskLinkUpdate      = &taskRule{ErrInvalid, "related_add and related_remove require an update to an active commitment or plan"}
	ErrTaskLinkIDs         = &taskRule{ErrInvalid, "related_add and related_remove must contain nonempty IDs of other tasks and must not overlap"}
	ErrTaskLinkTarget      = &taskRule{ErrInvalid, "related IDs must name visible tasks in the same space"}
	ErrLinkedTaskKind      = &taskRule{ErrConflict, "remove task links before changing the task into another kind of note"}
	ErrTaskFields          = &taskRule{ErrInvalid, "urgent and tag_ids are only available on commitment or plan tasks"}
	ErrTaskUpdate          = &taskRule{ErrInvalid, "set urgent and tag_ids only on create or update"}
	ErrTaskTagContext      = &taskRule{ErrInvalid, "tag_ids must name tags of the task's home context"}
	ErrTaskTagNameConflict = &taskRule{ErrConflict, "tag name already exists in the target context"}
)
