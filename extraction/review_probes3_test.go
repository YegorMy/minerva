package extraction_test

import (
	"crypto/sha256"
	"fmt"
	x "github.com/YegorMy/minerva/extraction"
	m "github.com/YegorMy/minerva/model"
	"testing"
)

func probe3Digest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func TestMissingOldConfigDoesNotTurnReplacementIntoIndependentApply(t *testing.T) {
	a, b := probe3Digest("a"), probe3Digest("b")
	win := m.WindowKey(probe3Digest("window"))
	wa, wb := m.WorkKey("sp", "alice", "c1", win, a), m.WorkKey("sp", "alice", "c1", win, b)
	old := m.OwnershipManifest{ConversationID: "c1", Version: 3, Windows: []m.OwnedWindow{{WorkKey: wa, WindowKey: string(win), Epoch: 1, ConfigID: a, Install: m.InstallActive, Complete: true, Items: []m.OwnedItem{{Ref: m.MemoryRef{Kind: m.RefBelief, ID: "old-belief", Revision: 1}}}}}}
	src := m.SourceManifest{ConversationID: "c1", Windows: []m.WindowRef{{Key: win}}}
	views := map[string]m.WorkView{wa: {SizeKnown: true, SizeBytes: 100}, wb: {Epoch: 1, Output: m.WorkMapped, Selected: true, Mapped: true, Writes: 1, SizeKnown: true, SizeBytes: 100}}
	control := x.PlanReplacement(old, src, b, "sp", "alice", views)
	if control.Mode != x.ModeHeld || control.Held != m.ReasonHeldPolicyDisabled {
		t.Fatalf("valid-config control: %+v", control)
	}
	for _, bad := range []string{"", "not-a-config"} {
		old.Windows[0].ConfigID = bad
		d := x.PlanReplacement(old, src, b, "sp", "alice", views)
		if d.Mode != x.ModeHeld {
			t.Errorf("old ConfigID=%q: replacement disabled, but mode=%s held=%s fresh=%+v holds=%+v", bad, d.Mode, d.Held, d.Fresh, d.Holds)
		}
	}
}
