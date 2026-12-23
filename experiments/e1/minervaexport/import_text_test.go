package minervaexport

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func importText(t *testing.T, value any) string {
	t.Helper()
	dir := t.TempDir()
	in := filepath.Join(dir, "input")
	if err := os.Mkdir(in, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]any{value})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(in, "conversations.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	s, err := minerva.Open(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.ImportPath(context.Background(), model.Auth{Principal: "test", Owner: true, Writable: true}, "chatgpt", origin, space, in); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestTopLevelAudioTranscriptionRemainsVisible(t *testing.T) {
	c := conv("audio", "n1", []nd{{id: "n1", role: "assistant", content: map[string]any{"content_type": "audio_transcription", "text": "Existing transcript."}}})
	rd, err := OpenReader(context.Background(), importText(t, c))
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	parts, d, err := rd.ReadContext(context.Background(), cid("audio"))
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || string(parts[0].Text) != "Existing transcript." || parts[0].Role != "assistant" {
		t.Fatalf("existing top-level transcript was omitted: parts=%d status=%s excluded=%v", len(parts), d.Status, d.ExcludedEvents)
	}
}

func TestExportedTextResolvesThroughCanonicalSpan(t *testing.T) {
	rd, err := OpenReader(context.Background(), store(t))
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	parts, _, err := rd.ReadContext(context.Background(), cid("main"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range parts {
		ref := model.SpanRef{EventID: p.EventID, Revision: p.Revision, PartIndex: p.PartIndex, End: len(p.Text)}
		quote, err := rd.svc.OpenSpan(context.Background(), owner, ref)
		if err != nil || quote.Text != string(p.Text) {
			ev, _ := rd.svc.OpenSource(context.Background(), owner, model.SourceRef{EventID: p.EventID, Revision: p.Revision})
			t.Fatalf("export's source coordinates do not resolve: part_kind=%s canonical_text_bytes=%d exported_bytes=%d err=%v",
				ev.Parts[p.PartIndex].Kind, len(ev.Parts[p.PartIndex].Text), len(p.Text), err)
		}
	}
}

func TestAvailableSpeakerIsPreserved(t *testing.T) {
	c := conv("speaker", "n1", []nd{{id: "n1", role: "user", content: text("A synthetic statement.")}})
	node := c["mapping"].(map[string]any)["n1"].(map[string]any)
	author := node["message"].(map[string]any)["author"].(map[string]any)
	author["name"] = "synthetic-speaker"
	rd, err := OpenReader(context.Background(), importText(t, c))
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	parts, _, err := rd.ReadContext(context.Background(), cid("speaker"))
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Speaker == nil || *parts[0].Speaker != "synthetic-speaker" {
		t.Fatal("available source author.name became speaker:null")
	}
}
