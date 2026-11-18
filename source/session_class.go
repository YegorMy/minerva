package source

import "context"

type SessionClass string

const (
	MainSession         SessionClass = "main"
	SubagentSession     SessionClass = "subagent"
	UnclassifiedSession SessionClass = "unclassified"
)

// SessionClassifier classifies a file using its original path and the bytes at
// readPath, which may belong to an immutable capture. An empty readPath means
// no complete bytes were captured.
type SessionClassifier interface {
	SessionClass(ctx context.Context, originalPath, readPath string) (SessionClass, error)
}
