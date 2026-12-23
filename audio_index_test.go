package minerva_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

// Nested and top-level audio transcripts are indexed and projected like text parts.
func TestAudioTranscriptsAreSearchableAndProjected(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "data"))
	exp := filepath.Join(t.TempDir(), "export")
	if err := os.Mkdir(exp, 0o700); err != nil {
		t.Fatal(err)
	}
	conv := `[{"conversation_id":"c1","current_node":"n3","mapping":{
"n0":{"id":"n0","message":null,"parent":null,"children":["n1"]},
"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":1,"content":{"content_type":"multimodal_text","parts":[{"content_type":"audio_transcription","text":"nestedtranscriptword spoken é","direction":"in"}]}},"parent":"n0","children":["n2"]},
"n2":{"id":"n2","message":{"id":"m2","author":{"role":"assistant"},"create_time":2,"content":{"content_type":"audio_transcription","text":"toplevelspokenword reply"}},"parent":"n1","children":["n3"]},
"n3":{"id":"n3","message":{"id":"m3","author":{"role":"user"},"create_time":3,"content":{"content_type":"text","parts":["ordinary"]}},"parent":"n2","children":[]}}}]`
	if err := os.WriteFile(filepath.Join(exp, "conversations.json"), []byte(conv), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportPath(ctx, owner, "chatgpt", "web", "sp", exp); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"nestedtranscriptword", "toplevelspokenword"} {
		p, err := s.SearchSources(ctx, owner, model.SearchQuery{SpaceID: "sp", Text: w, Limit: 10})
		if err != nil || len(p.Results) != 1 {
			t.Fatalf("%s: %v %+v", w, err, p)
		}
	}
	m, err := s.InspectEvidenceChunks(ctx, owner, "sp", model.ProjectionProfile{})
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, c := range m.Chunks {
		for _, sp := range c.SourceSpans {
			q, err := s.OpenSpan(ctx, owner, sp)
			if err != nil {
				t.Fatalf("chunk span does not resolve: %v", err)
			}
			if strings.Contains(q.Text, "nestedtranscriptword") || strings.Contains(q.Text, "toplevelspokenword") {
				found++
			}
		}
	}
	if len(m.Chunks) != 3 || found != 2 {
		t.Fatalf("chunks %d, transcript chunks %d", len(m.Chunks), found)
	}
}
