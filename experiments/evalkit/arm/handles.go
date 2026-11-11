package arm

// MemHandleTable is the in-memory, task-scoped HandleTable.
type MemHandleTable struct{}

// NewMemHandleTable returns an empty table for one logical task.
func NewMemHandleTable(task TaskKey) *MemHandleTable { return &MemHandleTable{} }

// CursorToken derives the deterministic opaque cursor for (handle, snapshot, raw).
func CursorToken(h Handle, snapshot, raw string) Cursor { return "" }

// Len is the number of issued handles.
func (t *MemHandleTable) Len() int { return 0 }

// Preview implements HandleTable.
func (t *MemHandleTable) Preview(targets []HandleTarget) []Handle { return nil }

// Issue implements HandleTable.
func (t *MemHandleTable) Issue(target HandleTarget) (Handle, error) { return "", nil }

// Resolve implements HandleTable.
func (t *MemHandleTable) Resolve(h Handle) (HandleTarget, bool) { return HandleTarget{}, false }

// IssueCursor implements HandleTable.
func (t *MemHandleTable) IssueCursor(h Handle, snapshot, raw string) Cursor { return "" }

// ResolveCursor implements HandleTable.
func (t *MemHandleTable) ResolveCursor(h Handle, snapshot string, c Cursor) (string, bool) {
	return "", false
}
