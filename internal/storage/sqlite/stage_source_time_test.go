package sqlite

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

// A day-precision source time reaches the manifest, the wire and a verified capture as a date,
// never as an instant; an instant source time keeps its wire form. Synthetic fixture.
func TestSourceTimeDayAndInstantReachManifestWireAndCapture(t *testing.T) {
	f := newSFX(t)
	inst := time.Date(2026, 11, 12, 20, 55, 0, 0, time.UTC) // real time of writing
	d1 := f.event("dc", "a/d1", "", "user", "text", 1, nil, `{}`, "synthetic day-stamped document text")
	d1.SourceTime = &model.SourceTime{At: "2026-11-12", Precision: model.SourceTimeDay, Source: "frontmatter_created"}
	d2 := f.event("dc", "a/d2", "a/d1", "assistant", "text", 2, &inst, `{}`, "synthetic instant reply")
	d2.SourceTime = model.InstantSourceTime(inst, "source_record")
	f.importConv("a", "chatgpt", "o1", "dc", "artDC", "a/d2", []model.Event{d1, d2})
	if _, err := f.s.PutTimeBinding(f.ctx, owner, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}); err != nil {
		t.Fatal(err)
	}
	cr := f.cutWindows(pa, "a", "dc", segBytes)
	p := cr.M.Path
	if p[0].OccurredAt != nil || p[0].SourceTime == nil || !p[0].SourceTime.Day() || p[0].SourceTime.Source != "frontmatter_created" || p[0].Zone != "Europe/Moscow" {
		t.Fatalf("day event in manifest: %+v", p[0])
	}
	if p[1].OccurredAt == nil || p[1].SourceTime == nil || p[1].SourceTime.Precision != model.SourceTimeInstant {
		t.Fatalf("instant event in manifest: %+v", p[1])
	}
	wire := string(cr.Wires[0])
	if !strings.Contains(wire, `"time":"2026-11-12"`) || !strings.Contains(wire, `"time":"2026-11-12T20:55:00Z"`) {
		t.Fatalf("wire times: %s", wire)
	}
	cfg := stageConfig(cr.M.TimeBindingSHA256, segBytes)
	f.n++
	rec := f.newJob(pa, fmt.Sprintf("ledger-%d", f.n), cfg)
	we := f.newWork(pa, rec, "dc", cr.Windows[0])
	req := f.capReq(pa, rec, we, cr, 0, "dc")
	if _, err := f.s.CaptureWindow(f.ctx, pa, rec.ID, req); err != nil {
		t.Fatalf("capture with a day event: %v", err)
	}
}
