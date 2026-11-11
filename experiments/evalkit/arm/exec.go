package arm

import (
	"context"
	"errors"

	"aluna/minerva/model"
)

// Handle is an opaque token ("h1", "h2", ...) for one HandleTarget, issued in committed
// delivery order within one logical task. Equal strings in different tables are unrelated.
type Handle string

// Cursor is an opaque paging token bound to one Handle and snapshot.
type Cursor string

// HandleTarget is the executor-side meaning of a Handle: exactly one of a memory
// reference (kind, id, exact revision) or a source span (event, revision, part, start,
// end, part SHA). It reuses the model types; arms and models never see it.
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
		if err := t.Span.ValidateShape(); err != nil {
			return err
		}
		if !isLowerHexSHA256(t.Span.PartSHA256) {
			return errors.New("arm: span target needs lowercase 64-hex PartSHA256")
		}
		return nil
	}
	return errors.New("arm: handle target is empty")
}

// isLowerHexSHA256 reports whether s is exactly 64 lowercase hex characters. The model
// type keeps the digest optional; an exact issued target requires it. Matching it to
// the stored content stays with the dispatcher/store.
func isLowerHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// HandleTable maps handles to product targets. One table belongs to one logical task
// (TaskKey) and its pinned store/index snapshot; a case-wide table is not allowed.
//
// Issue is called only for material in a COMMITTED delivered tool result, in the same
// commit as the result. A candidate dropped by packing gets no handle and therefore no
// drill-down or citation right. One exact target reuses its handle. Issuance order and
// content survive resume.
type HandleTable interface {
	// Preview returns the handles Issue would return for targets, in order, without
	// issuing: existing targets keep their handle, new ones continue the sequence, a
	// repeated target within the list maps to one handle. Used to size whole-unit
	// truncation before the commit.
	Preview(targets []HandleTarget) []Handle
	// Issue returns the handle for target, creating the next sequential one on first
	// committed delivery.
	Issue(target HandleTarget) (Handle, error)
	// Resolve returns the target, or ok=false for a foreign, stale, undelivered or
	// unknown handle (the executor reports it as ToolRefused).
	Resolve(h Handle) (target HandleTarget, ok bool)
	// IssueCursor wraps a product cursor from the dispatcher into an opaque Cursor
	// bound to handle and snapshot.
	IssueCursor(h Handle, snapshot, raw string) Cursor
	// ResolveCursor verifies the binding and returns the raw product cursor for the
	// dispatcher; ok=false on any mismatch.
	ResolveCursor(h Handle, snapshot string, c Cursor) (raw string, ok bool)
}

// Outcome is the executor's result for one parent logical task.
type Outcome struct {
	Code TerminalOutcome `json:"code"`
	// Final is set only when Code == OutcomeFinal.
	Final *Final `json:"final,omitempty"`
	// TranscriptSHA256 identifies the immutable transcript (private bytes stay private).
	TranscriptSHA256 string `json:"transcript_sha256"`
	// Decisions counts committed model decisions (the one returning final included).
	Decisions int `json:"decisions"`
	// ToolCalls counts committed tool steps, bootstrap included.
	ToolCalls int `json:"tool_calls"`
	// DeliveredBytes sums delivered retrieval bytes, repeats included.
	DeliveredBytes int `json:"delivered_bytes"`
	// Retries counts failed technical attempts that were retried or exhausted.
	Retries int `json:"retries"`
}

// Executor drives an Arm over one case. Implementations own model and tool effects,
// admission before every paid attempt, retries, unknown handling, fencing, journal,
// order and limit enforcement (including step_limit), and the request fingerprint
// (computed only by the executor from the actual assembled request and pinned profile).
// task.CaseID must equal in.CaseID and task.Cell must equal the arm's spec ID. Run is
// resumable: calling it again with the same journal continues or returns the terminal.
type Executor interface {
	Run(ctx context.Context, a Arm, task TaskKey, in CaseInput) (Outcome, error)
}
