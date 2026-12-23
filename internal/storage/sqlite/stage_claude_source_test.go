package sqlite

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

func claudeCompactFX(t *testing.T) *sfx {
	t.Helper()
	f := newSFX(t)
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	u := f.event("cc", "cc/u", "", "user", "user", 1, &at, `{}`, "same words")
	f.importConv("a", "claude", "mac", "cc", "art-cc-start", u.ID, []model.Event{u})
	answer := f.event("cc", "cc/a", u.ID, "assistant", "assistant", 2, &at, `{}`, "historic answer")
	boundary := f.event("cc", "cc/compact", "", "", "system", 3, &at, `{"type":"system","subtype":"compact_boundary","parentUuid":null,"logicalParentUuid":"a","compactMetadata":{"preservedSegment":{"headUuid":"a","anchorUuid":"summary","tailUuid":"a"}}}`)
	summary := f.event("cc", "cc/summary", boundary.ID, "user", "user", 4, &at, `{"isCompactSummary":true}`)
	summary.Parts = []model.Part{{Kind: "compact_summary_text", Text: "excluded summary"}, {Kind: "injected_text", Text: "excluded wrapper"}, {Kind: "meta_text", Text: "excluded metadata"}}
	tool := f.event("cc", "cc/tool", answer.ID, "tool", "tool_result", 5, &at, `{}`, "excluded tool")
	last := f.event("cc", "cc/last", answer.ID, "user", "user", 7, &at, `{}`, "same words")
	f.importConv("a", "claude", "mac", "cc", "art-cc-tail", last.ID, []model.Event{answer, boundary, summary, tool, last})
	// A preserved message is the same source event, now parented to the summary.
	// Blindly linking boundary -> logical parent would create a -> summary -> boundary -> a.
	answer.ParentID, answer.Ordinal = summary.ID, 6
	f.importConv("a", "claude", "mac", "cc", "art-cc-preserved", last.ID, []model.Event{answer, answer})
	return f
}

func TestClaudeCompactSessionHistoryOnceAndVerifiedCapture(t *testing.T) {
	f := claudeCompactFX(t)
	cr := f.cutWindows(pa, "a", "cc", segBytes)
	var ids []string
	for _, ev := range cr.M.Path {
		ids = append(ids, ev.EventID)
		if ev.OccurredAt == nil || !ev.OccurredAt.Equal(time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)) {
			t.Fatal("source time changed", ev)
		}
	}
	if !reflect.DeepEqual(ids, []string{"cc/u", "cc/a", "cc/last"}) || len(cr.M.Parts) != 3 {
		t.Fatal("lost history, duplicate preserved event, or excluded text", ids, cr.M.Parts)
	}
	if cr.M.Path[1].ParentEventID != "cc/summary" || cr.M.Parts[1].Revision != 2 {
		t.Fatal("projection rewrote canonical lineage or used an old revision")
	}
	if cr.M.ProjectionVersion != model.VisiblePartsVersion || cr.M.ActiveLeafEventID != "cc/last" {
		t.Fatal("changed visibility filter or active leaf")
	}
	for _, p := range cr.M.Parts {
		// Reading a pre-compact part must use the same projection as ReadManifest.
		if _, err := f.s.ReadSlice(f.ctx, pa, sliceFor(cr.M, p.EventID, p.PartIndex)); err != nil {
			t.Fatal("historical slice rejected", err)
		}
	}
	cfg := stageConfig(cr.M.TimeBindingSHA256, segBytes)
	job := f.newJob(pa, "claude-compact-ledger", cfg)
	we := f.newWork(pa, job, "cc", cr.Windows[0])
	if _, err := f.s.CaptureWindow(f.ctx, pa, job.ID, f.capReq(pa, job, we, cr, 0, "cc")); err != nil {
		t.Fatal("full chronological window failed authoritative capture", err)
	}
}

func TestClaudeSessionMissingParentAndProviderIsolation(t *testing.T) {
	for _, provider := range []string{"claude", "chatgpt", "codex", "hivedocs"} {
		t.Run(provider, func(t *testing.T) {
			f := newSFX(t)
			evs := []model.Event{
				f.event("gap", "gap/old", "", "user", "user", 1, &t1, `{}`, "early dialogue"),
				f.event("gap", "gap/fire", "gap/missing", "", "system", 2, &t1, `{"type":"system","subtype":"scheduled_task_fire"}`),
				f.event("gap", "gap/new", "gap/fire", "assistant", "assistant", 3, &t1, `{}`, "later dialogue"),
			}
			f.importConv("a", provider, "o", "gap", "art-gap", "gap/new", evs)
			m, status, err := f.s.ReadManifest(f.ctx, pa, "a", "gap")
			if err != nil {
				t.Fatal(err)
			}
			if provider == "claude" {
				if status != model.ReadOK || len(m.Parts) != 2 {
					t.Fatal("missing runtime parent hid session dialogue", status, m)
				}
			} else if status != model.ReadUnavailable || len(m.Parts) != 0 {
				t.Fatal("changed another provider's ancestry policy", provider, status)
			}
		})
	}
}

func TestClaudeSessionHistoricalProtectionAndProjectionProbe(t *testing.T) {
	f := claudeCompactFX(t)
	conv, err := loadConvRow(f.ctx, f.s.db, "cc")
	if err != nil {
		t.Fatal(err)
	}
	current, err := f.s.signalsTx(f.ctx, f.s.db, pa, conv)
	if err != nil {
		t.Fatal(err)
	}
	conv.Provider = "codex" // same metadata, previous selected-path probe format
	previous, err := f.s.signalsTx(f.ctx, f.s.db, pa, conv)
	if err != nil || current.SHA == previous.SHA {
		t.Fatal("projection policy change must invalidate old Claude probes", err)
	}
	f.deny("cc/u")
	m, status, err := f.s.ReadManifest(f.ctx, pa, "a", "cc")
	if err != nil || status != model.ReadDenied || len(m.Parts) != 0 {
		t.Fatal("denied historical text became a partial successful source", status, err)
	}
	f.allow()
	before, _, err := f.s.ReadManifest(f.ctx, pa, "a", "cc")
	if err != nil {
		t.Fatal(err)
	}
	sl := sliceFor(before, "cc/u", 0)
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art-cc-start"); err != nil {
		t.Fatal(err)
	}
	m, status, err = f.s.ReadManifest(f.ctx, pa, "a", "cc")
	if err != nil || status != model.ReadTombstoned || len(m.Parts) != 0 {
		t.Fatal("deleted historical text became a smaller complete source", status, err)
	}
	if _, err := f.s.ReadSlice(f.ctx, pa, sl); !errors.Is(err, model.ErrDeleted) {
		t.Fatal("deleted historical slice readable", err)
	}
}
