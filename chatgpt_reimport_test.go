package minerva_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/adapters/chatgpt"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

// legacyChatGPT behaves like adapter version 1: nested audio_transcription parts have no Part.Text.
type legacyChatGPT struct {
	source.Adapter
	legacy bool
}

func (a *legacyChatGPT) Inspect(ctx context.Context, s source.Snapshot) (source.Manifest, error) {
	m, err := a.Adapter.Inspect(ctx, s)
	if a.legacy {
		m.Version = "1"
	}
	return m, err
}

func (a *legacyChatGPT) Open(ctx context.Context, s source.Snapshot, c source.Checkpoint) (source.Stream, error) {
	st, err := a.Adapter.Open(ctx, s, c)
	if err != nil || !a.legacy {
		return st, err
	}
	return &legacyStream{st}, nil
}

type legacyStream struct{ source.Stream }

func (s *legacyStream) Next(ctx context.Context) (source.Record, error) {
	r, err := s.Stream.Next(ctx)
	if err == nil && r.Event != nil {
		for i := range r.Event.Parts {
			if r.Event.Parts[i].Kind == "audio_transcription" {
				r.Event.Parts[i].Text = ""
			}
		}
	}
	return r, err
}

func TestChatGPTAdapterV2ReimportOverV1Store(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	exp := filepath.Join(root, "export")
	if err := os.Mkdir(exp, 0o700); err != nil {
		t.Fatal(err)
	}
	conv := `[{"conversation_id":"c1","current_node":"n2","mapping":{
"n0":{"id":"n0","message":null,"parent":null,"children":["n1"]},
"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":1,"content":{"content_type":"text","parts":["plain question"]}},"parent":"n0","children":["n2"]},
"n2":{"id":"n2","message":{"id":"m2","author":{"role":"assistant"},"create_time":2,"content":{"content_type":"multimodal_text","parts":[{"content_type":"audio_transcription","text":"said \"aloud\" é","direction":"out"}]}},"parent":"n1","children":[]}}}]`
	if err := os.WriteFile(filepath.Join(exp, "conversations.json"), []byte(conv), 0o600); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(root, "data", "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(ctx, filepath.Join(root, "data"), blobs)
	if err != nil {
		t.Fatal(err)
	}
	ad := &legacyChatGPT{Adapter: chatgpt.New(), legacy: true}
	s, err := minerva.New(repo, repo, blobs, ad)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	imp := func() model.ImportReceipt {
		t.Helper()
		snap, cleanup, err := source.Capture(ctx, exp, "chatgpt")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		r, err := s.ImportSnapshot(ctx, owner, "chatgpt", "web", "sp", snap)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r1 := imp()
	if r1.Created != 2 {
		t.Fatalf("first import: %+v", r1)
	}
	ev := app.EventID("sp", "chatgpt", "web", "c1", "m2")
	old, err := s.OpenSource(ctx, owner, model.SourceRef{EventID: ev})
	if err != nil || old.Revision != 1 || old.Parts[0].Text != "" {
		t.Fatalf("old store: %v %+v", err, old)
	}

	ad.legacy = false
	r2 := imp()
	if r2.Revised != 1 || r2.Created != 0 || r2.Unchanged != 1 {
		t.Fatalf("v2 over v1: %+v", r2)
	}
	cur, err := s.OpenSource(ctx, owner, model.SourceRef{EventID: ev})
	if err != nil || cur.Revision != 2 || cur.Parts[0].Kind != "audio_transcription" || cur.Parts[0].Text != "said \"aloud\" é" {
		t.Fatalf("new revision: %v %+v", err, cur)
	}
	prior, err := s.OpenSource(ctx, owner, model.SourceRef{EventID: ev, Revision: 1})
	if err != nil || prior.Parts[0].Text != "" || prior.Revision != 1 {
		t.Fatalf("prior revision changed: %v %+v", err, prior)
	}
	if q, err := s.OpenSpan(ctx, owner, model.SpanRef{EventID: ev, Revision: 2, PartIndex: 0, Start: 0, End: len(cur.Parts[0].Text)}); err != nil || q.Text != cur.Parts[0].Text {
		t.Fatalf("span on new revision: %v", err)
	}

	r3 := imp()
	if r3.Created != 0 || r3.Revised != 0 || r3.Unchanged != 2 {
		t.Fatalf("third import not idempotent: %+v", r3)
	}
	if again, _ := s.OpenSource(ctx, owner, model.SourceRef{EventID: ev}); again.Revision != 2 {
		t.Fatal("revision advanced")
	}
}
