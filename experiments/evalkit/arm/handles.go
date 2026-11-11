package arm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
)

// MemHandleTable is the in-memory, task-scoped HandleTable: sequential handles h1, h2,
// ... in committed delivery order, one handle per exact target. It is rebuilt on resume
// by re-issuing the journaled targets in order.
type MemHandleTable struct {
	mu      sync.Mutex
	task    TaskKey
	byKey   map[string]Handle
	targets []HandleTarget
	cursors map[Cursor]cursorBinding
}

type cursorBinding struct {
	handle   Handle
	snapshot string
	raw      string
}

// NewMemHandleTable returns an empty table for one logical task.
func NewMemHandleTable(task TaskKey) *MemHandleTable {
	return &MemHandleTable{task: task, byKey: map[string]Handle{}, cursors: map[Cursor]cursorBinding{}}
}

// CursorToken derives the deterministic opaque cursor for (handle, snapshot, raw), so
// that it can be re-issued identically after a resume.
func CursorToken(h Handle, snapshot, raw string) Cursor {
	sum := sha256.Sum256([]byte(string(h) + "\x00" + snapshot + "\x00" + raw))
	return Cursor("c-" + hex.EncodeToString(sum[:8]))
}

func targetKey(t HandleTarget) string {
	b, _ := json.Marshal(t)
	return string(b)
}

// Len is the number of issued handles.
func (t *MemHandleTable) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.targets)
}

// Preview implements HandleTable.
func (t *MemHandleTable) Preview(targets []HandleTarget) []Handle {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := len(t.targets)
	seen := map[string]Handle{}
	out := make([]Handle, len(targets))
	for i, tg := range targets {
		k := targetKey(tg)
		switch {
		case t.byKey[k] != "":
			out[i] = t.byKey[k]
		case seen[k] != "":
			out[i] = seen[k]
		default:
			next++
			seen[k] = Handle(fmt.Sprintf("h%d", next))
			out[i] = seen[k]
		}
	}
	return out
}

// Issue implements HandleTable.
func (t *MemHandleTable) Issue(target HandleTarget) (Handle, error) {
	if err := target.Validate(); err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	k := targetKey(target)
	if h, ok := t.byKey[k]; ok {
		return h, nil
	}
	t.targets = append(t.targets, target)
	h := Handle(fmt.Sprintf("h%d", len(t.targets)))
	t.byKey[k] = h
	return h, nil
}

// Resolve implements HandleTable.
func (t *MemHandleTable) Resolve(h Handle) (HandleTarget, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var n int
	if _, err := fmt.Sscanf(string(h), "h%d", &n); err != nil || n < 1 || n > len(t.targets) || string(h) != fmt.Sprintf("h%d", n) {
		return HandleTarget{}, false
	}
	return t.targets[n-1], true
}

// IssueCursor implements HandleTable.
func (t *MemHandleTable) IssueCursor(h Handle, snapshot, raw string) Cursor {
	c := CursorToken(h, snapshot, raw)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cursors[c] = cursorBinding{h, snapshot, raw}
	return c
}

// ResolveCursor implements HandleTable.
func (t *MemHandleTable) ResolveCursor(h Handle, snapshot string, c Cursor) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b, ok := t.cursors[c]
	if !ok || b.handle != h || b.snapshot != snapshot {
		return "", false
	}
	return b.raw, true
}
