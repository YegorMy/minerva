package model

import "testing"

func TestVisibleEventV2(t *testing.T) {
	for _, c := range []struct {
		role, kind string
		visible    bool
	}{
		{"user", "user", true}, {"assistant", "assistant", true}, {"user", "response_item", true}, {"assistant", "response_item", true},
		{"assistant", "user", false}, {"user", "future_kind", false}, {"tool", "response_item", false}, {"assistant", "analysis", false}, {"user", "subagent", false},
		{"other", "document", true}, {"user", "text", true}, {"assistant", "multimodal_text", true}, {"assistant", "audio_transcription", true},
	} {
		if got := VisibleEvent(c.role, c.kind); got != c.visible {
			t.Errorf("%s/%s=%v", c.role, c.kind, got)
		}
	}
}

func TestVisibilityVersionChangesConfigIdentity(t *testing.T) {
	current := testConfig()
	old := current
	old.VisibleParts = "visible-parts/1"
	if current.VisibleParts != "visible-parts/2" || current.ID() == old.ID() {
		t.Fatal("visibility semantics must have a separate config identity")
	}
}
