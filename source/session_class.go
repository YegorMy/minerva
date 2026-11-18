package source

import "context"

type SessionClass string

const (
	MainSession         SessionClass = "main"
	SubagentSession     SessionClass = "subagent"
	UnclassifiedSession SessionClass = "unclassified"
)

// SessionClassifier classifies a file using its original path and the bytes at
// readPath, which may belong to an immutable capture.
type SessionClassifier interface {
	SessionClass(ctx context.Context, originalPath, readPath string) (SessionClass, error)
}
