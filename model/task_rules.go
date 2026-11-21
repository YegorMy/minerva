package model

import "errors"

// Only static task field rules may travel with an owner error code.
type taskRule struct {
	kind error
	rule string
}

func (e *taskRule) Error() string { return e.kind.Error() + ": " + e.rule }
func (e *taskRule) Unwrap() error { return e.kind }

func TaskFieldRule(err error) string {
	var e *taskRule
	if errors.As(err, &e) {
		return e.rule
	}
	return ""
}

var (
	ErrTaskFields          = &taskRule{ErrInvalid, "urgent and tag_ids are only available on commitment or plan tasks"}
	ErrTaskUpdate          = &taskRule{ErrInvalid, "set urgent and tag_ids only on create or update"}
	ErrTaskTagContext      = &taskRule{ErrInvalid, "tag_ids must name tags of the task's home context"}
	ErrTaskTagNameConflict = &taskRule{ErrConflict, "tag name already exists in the target context"}
)
