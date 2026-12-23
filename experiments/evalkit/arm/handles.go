package arm

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/model"
)

// Handle is the short name ("h1", "h2", ...) the model uses for one delivered source or
// memory reference. Handles are issued in delivery order, per task.
type Handle string

// HandleTarget is what a Handle stands for: a memory reference or a source span. The
// arm and the model only ever see the Handle.
type HandleTarget struct {
	Memory *model.MemoryRef `json:"memory,omitempty"`
	Span   *model.SpanRef   `json:"span,omitempty"`
}

// Validate requires exactly one well-formed target.
func (t HandleTarget) Validate() error {
	switch {
	case t.Memory != nil && t.Span != nil:
		return errors.New("arm: handle target has both memory and span")
	case t.Memory != nil:
		return t.Memory.Validate()
	case t.Span != nil:
		return t.Span.ValidateShape()
	}
	return errors.New("arm: handle target is empty")
}

// HandleTable remembers which handles were issued in one task, so a handle the model
// invented is refused. It lives in memory and is rebuilt on resume from the journal.
type HandleTable struct {
	targets []HandleTarget
	byKey   map[string]Handle
}

// NewHandleTable returns an empty table.
func NewHandleTable() *HandleTable { return &HandleTable{byKey: map[string]Handle{}} }

func targetKey(t HandleTarget) string {
	b, _ := json.Marshal(t)
	return string(b)
}

// Preview returns the handles Issue would return for targets, without issuing. It lets
// the executor size a result before deciding which items fit.
func (t *HandleTable) Preview(targets []HandleTarget) []Handle {
	next := len(t.targets)
	fresh := map[string]Handle{}
	out := make([]Handle, len(targets))
	for i, tg := range targets {
		k := targetKey(tg)
		switch {
		case t.byKey[k] != "":
			out[i] = t.byKey[k]
		case fresh[k] != "":
			out[i] = fresh[k]
		default:
			next++
			fresh[k] = Handle(fmt.Sprintf("h%d", next))
			out[i] = fresh[k]
		}
	}
	return out
}

// Issue returns the handle of target, creating the next one on first delivery.
func (t *HandleTable) Issue(target HandleTarget) (Handle, error) {
	if err := target.Validate(); err != nil {
		return "", err
	}
	k := targetKey(target)
	if h, ok := t.byKey[k]; ok {
		return h, nil
	}
	t.targets = append(t.targets, target)
	h := Handle(fmt.Sprintf("h%d", len(t.targets)))
	t.byKey[k] = h
	return h, nil
}

// Resolve returns the target of an issued handle; ok is false for any other string.
func (t *HandleTable) Resolve(h Handle) (HandleTarget, bool) {
	var n int
	if _, err := fmt.Sscanf(string(h), "h%d", &n); err != nil || n < 1 || n > len(t.targets) || string(h) != fmt.Sprintf("h%d", n) {
		return HandleTarget{}, false
	}
	return t.targets[n-1], true
}

// CitationCheck is the shared final check. parsed are the handles parsed from the answer
// itself; cached is Final.Cited, which when non-nil must equal parsed. Every parsed
// handle must have been issued in this task.
func CitationCheck(parsed, cached []Handle, table *HandleTable) error {
	if cached != nil && !sameHandles(parsed, cached) {
		return errors.New("arm: cached citations differ from the answer")
	}
	for _, h := range parsed {
		if _, ok := table.Resolve(h); !ok {
			return fmt.Errorf("arm: cited handle %q was not delivered", h)
		}
	}
	return nil
}

func sameHandles(a, b []Handle) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
