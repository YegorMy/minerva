package sqlite

import (
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

// A not_after bound reaches the manifest, the wire (as "≤" + instant) and a verified capture, and
// never becomes OccurredAt. Synthetic fixture.
func TestSourceTimeNotAfterReachesManifestWireAndCapture(t *testing.T) {
	f := newSFX(t)
	d1 := f.event("nc", "a/b1", "", "user", "text", 1, nil, `{}`, "synthetic bounded document text")
	d1.SourceTime = &model.SourceTime{At: "2026-11-12T10:00:00Z", Precision: model.SourceTimeNotAfter, Source: "git_commit"}
	f.importConv("a", "chatgpt", "o1", "nc", "artNC", "a/b1", []model.Event{d1})
	if _, err := f.s.PutTimeBinding(f.ctx, owner, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}); err != nil {
		t.Fatal(err)
	}
	cr := f.cutWindows(pa, "a", "nc", segBytes)
	p := cr.M.Path[0]
	if p.OccurredAt != nil || p.SourceTime == nil || !p.SourceTime.NotAfter() || p.SourceTime.Source != "git_commit" {
		t.Fatalf("bound in manifest: %+v", p)
	}
	if !strings.Contains(string(cr.Wires[0]), `"time":"≤2026-11-12T10:00:00Z"`) {
		t.Fatalf("wire: %s", cr.Wires[0])
	}
	cfg := stageConfig(cr.M.TimeBindingSHA256, segBytes)
	f.n++
	rec := f.newJob(pa, fmt.Sprintf("ledger-%d", f.n), cfg)
	we := f.newWork(pa, rec, "nc", cr.Windows[0])
	if _, err := f.s.CaptureWindow(f.ctx, pa, rec.ID, f.capReq(pa, rec, we, cr, 0, "nc")); err != nil {
		t.Fatalf("capture with a bound event: %v", err)
	}
}
