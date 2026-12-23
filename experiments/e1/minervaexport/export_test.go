package minervaexport

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

type nd struct {
	id, parent, role, ctype string
	content                 any // content map
	meta                    any
	t                       float64
}

func conv(key, current string, nodes []nd) map[string]any {
	mapping := map[string]any{"root": map[string]any{"id": "root", "message": nil, "parent": nil, "children": []string{}}}
	for _, n := range nodes {
		msg := map[string]any{"id": "m-" + n.id, "author": map[string]any{"role": n.role}, "create_time": n.t, "content": n.content}
		if n.meta != nil {
			msg["metadata"] = n.meta
		}
		p := n.parent
		if p == "" {
			p = "root"
		}
		mapping[n.id] = map[string]any{"id": n.id, "message": msg, "parent": p, "children": []string{}}
	}
	return map[string]any{"conversation_id": key, "title": "t", "current_node": current, "mapping": mapping}
}

func text(s string) map[string]any {
	return map[string]any{"content_type": "text", "parts": []any{s}}
}

const (
	origin = "chatgpt-web"
	space  = "e1"
)

func cid(key string) string { return app.ConversationID(space, "chatgpt", origin, key) }

// store imports a synthetic export into a fresh Minerva data dir.
func store(t *testing.T) string {
	t.Helper()
	big := strings.Repeat("Большой \"абзац\" <x> &   \U0001F600 ", 1500) // ~60 KB, needs slicing
	convs := []any{
		conv("main", "n8", []nd{
			{id: "n0", role: "system", content: text(""), t: 1},
			{id: "n1", parent: "n0", role: "user", content: text("first question \"quoted\" <b>"), t: 2},
			{id: "n2", parent: "n1", role: "assistant", content: map[string]any{"content_type": "thoughts", "thoughts": []any{map[string]any{"content": "secret thought"}}}, t: 3},
			{id: "n3", parent: "n2", role: "assistant", content: map[string]any{"content_type": "reasoning_recap", "content": "recap"}, t: 4},
			{id: "n4a", parent: "n3", role: "assistant", content: text("OFFBRANCH answer"), t: 5},
			{id: "n4", parent: "n3", role: "assistant", content: text("current answer"), t: 6},
			{id: "n5", parent: "n4", role: "user", t: 7, meta: map[string]any{"attachments": []any{map[string]any{"id": "f1", "name": "x.pdf", "mime_type": "application/pdf"}}},
				content: map[string]any{"content_type": "multimodal_text", "parts": []any{
					map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "file-service://a"},
					"caption text",
					map[string]any{"content_type": "audio_transcription", "text": "user said aloud", "direction": "in"},
				}}},
			{id: "n6", parent: "n5", role: "assistant", t: 8, content: map[string]any{"content_type": "multimodal_text", "parts": []any{
				map[string]any{"content_type": "audio_transcription", "text": "assistant said aloud", "direction": "out"}, big}}},
			{id: "n7", parent: "n6", role: "tool", content: text("tool output"), t: 9},
			{id: "n8", parent: "n7", role: "assistant", content: text("final"), t: 10},
		}),
		conv("attach", "a1", []nd{{id: "a1", role: "user", t: 1, content: map[string]any{"content_type": "multimodal_text", "parts": []any{
			map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "x"}}}}}),
		conv("thoughtsonly", "e1", []nd{{id: "e1", role: "assistant", t: 1, content: map[string]any{"content_type": "thoughts", "thoughts": []any{}}}}),
	}
	raw, err := json.Marshal(convs)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exp := filepath.Join(dir, "export")
	if err := os.Mkdir(exp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exp, "conversations.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	s, err := minerva.Open(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	if _, err := s.ImportPath(context.Background(), auth, "chatgpt", origin, space, exp); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestReadContextVisibility(t *testing.T) {
	data := store(t)
	rd, err := OpenReader(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	parts, d, err := rd.ReadContext(context.Background(), cid("main"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range parts {
		got = append(got, p.Role+":"+string(p.Text[:min(len(p.Text), 12)]))
		if bytes.Contains(p.Text, []byte("OFFBRANCH")) || bytes.Contains(p.Text, []byte("secret")) || bytes.Contains(p.Text, []byte("tool output")) {
			t.Fatal("invisible content exported")
		}
	}
	if len(parts) != 7 {
		t.Fatalf("parts %v", got)
	}
	if parts[0].Role != "user" || parts[1].Role != "assistant" || parts[2].Role != "user" || string(parts[3].Text) != "user said aloud" ||
		parts[3].Role != "user" || string(parts[4].Text) != "assistant said aloud" || parts[4].Role != "assistant" || parts[6].Text == nil || string(parts[6].Text) != "final" {
		t.Fatalf("order/roles: %v", got)
	}
	if parts[2].PartIndex != 1 || parts[3].PartIndex != 2 || parts[4].PartIndex != 0 || parts[5].PartIndex != 1 {
		t.Fatal("part indexes are not the source part indexes")
	}
	if parts[0].Time == nil || d.Status != StatusOK {
		t.Fatalf("time or status: %+v", d)
	}
	if d.ExcludedEvents["assistant/thoughts"] != 1 || d.ExcludedEvents["assistant/reasoning_recap"] != 1 || d.ExcludedEvents["tool/text"] != 1 || d.ExcludedEvents["system/text"] != 1 {
		t.Fatalf("excluded events: %+v", d.ExcludedEvents)
	}
	if d.AssetParts["image_asset_pointer"] != 1 || d.MetadataAttachments["application/pdf"] != 1 || d.EventsOnPath != 9 {
		t.Fatalf("diagnostics: %+v", d)
	}
}

func TestNonVisibleContextsAreExplicit(t *testing.T) {
	data := store(t)
	rd, err := OpenReader(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	for key, want := range map[string]string{"attach": StatusAttachmentOnly, "thoughtsonly": StatusEmpty} {
		parts, d, err := rd.ReadContext(context.Background(), cid(key))
		if err != nil || len(parts) != 0 || d.Status != want {
			t.Fatalf("%s: %v %+v", key, err, d)
		}
	}
	if _, _, err := rd.ReadContext(context.Background(), "conv_missing"); err == nil {
		t.Fatal("unknown conversation accepted")
	}
}

func run(t *testing.T, data, out string, ids []string, limit int) Summary {
	t.Helper()
	s, err := Export(context.Background(), Options{DataDir: data, Conversations: ids, OutDir: out, SnapshotID: "snap-1", SegmentBytes: limit,
		InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: strings.Repeat("ab", 32)}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestExportRoundTripDeterministicAndSidecar(t *testing.T) {
	data := store(t)
	ids := []string{cid("main"), cid("attach"), cid("thoughtsonly")}
	o1, o2 := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	s1, s2 := run(t, data, o1, ids, 4096), run(t, data, o2, ids, 4096)
	if s1.ManifestSHA256 != s2.ManifestSHA256 || s1.DiagnosticsSHA256 != s2.DiagnosticsSHA256 {
		t.Fatal("summaries differ")
	}
	ex, err := artifact.ReadExport(o1)
	if err != nil {
		t.Fatal(err)
	}
	if ex.Manifest.Suite != artifact.SuiteReal || len(ex.Manifest.Contexts) != 1 || ex.Manifest.Contexts[0].FamilyID != ids[0] ||
		s1.Skipped[StatusAttachmentOnly] != 1 || s1.Skipped[StatusEmpty] != 1 || s1.SlicedParts != 1 || s1.Segments < 10 {
		t.Fatalf("%+v %+v", ex.Manifest.Contexts[0].ContextID, s1)
	}
	for _, s := range ex.Manifest.Contexts[0].Segments {
		w, err := ex.WireInput(s)
		if err != nil || len(w) > 4096 || bytes.Contains(w, []byte("OFFBRANCH")) || bytes.Contains(w, []byte("secret thought")) {
			t.Fatalf("segment %s: %v", s.SegmentID, err)
		}
	}
	// byte-identical trees
	for _, rel := range walk(t, o1) {
		a, _ := os.ReadFile(filepath.Join(o1, rel))
		b, err := os.ReadFile(filepath.Join(o2, rel))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("%s differs between runs", rel)
		}
	}
	if len(walk(t, o1)) != len(walk(t, o2)) {
		t.Fatal("file sets differ")
	}
	raw, err := os.ReadFile(filepath.Join(o1, DiagnosticsName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("first question")) || bytes.Contains(raw, []byte("x.pdf")) || !bytes.Contains(raw, []byte(`"application/pdf":1`)) {
		t.Fatal("sidecar leaks text or lacks attachment type counts")
	}
	if _, err := Export(context.Background(), Options{DataDir: data, Conversations: ids, OutDir: o1, SnapshotID: "x"}); err == nil {
		t.Fatal("non-empty out dir accepted")
	}
}

func TestExportErrors(t *testing.T) {
	data := store(t)
	out := func() string { return filepath.Join(t.TempDir(), "o") }
	if _, err := Export(context.Background(), Options{DataDir: data, Conversations: []string{cid("attach")}, OutDir: out(), SnapshotID: "s"}); err == nil {
		t.Fatal("export with nothing visible succeeded")
	}
	if _, err := Export(context.Background(), Options{DataDir: data, Conversations: []string{cid("main")}, OutDir: out(), SnapshotID: "s", SegmentBytes: 60}); err == nil {
		t.Fatal("limit smaller than framing accepted")
	}
	if _, err := Export(context.Background(), Options{DataDir: data, Conversations: []string{cid("main"), cid("main")}, OutDir: out(), SnapshotID: "s"}); err == nil {
		t.Fatal("repeated id accepted")
	}
	if _, err := Export(context.Background(), Options{DataDir: filepath.Join(t.TempDir(), "missing"), Conversations: []string{"x"}, OutDir: out(), SnapshotID: "s"}); err == nil {
		t.Fatal("missing data dir accepted")
	}
}

func walk(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			r, _ := filepath.Rel(root, p)
			out = append(out, r)
		}
		return nil
	})
	return out
}

func TestEveryAliasResolvesThroughOpenSpan(t *testing.T) {
	data := store(t)
	out := filepath.Join(t.TempDir(), "o")
	run(t, data, out, []string{cid("main")}, 2048)
	ex, err := artifact.ReadExport(out)
	if err != nil {
		t.Fatal(err)
	}
	rd, err := OpenReader(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	n := 0
	for _, s := range ex.Manifest.Contexts[0].Segments {
		als, err := ex.Aliases(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range als {
			whole, err := ex.Canonical(a.CanonicalTextSHA256)
			if err != nil {
				t.Fatal(err)
			}
			q, err := rd.svc.OpenSpan(context.Background(), owner, model.SpanRef{EventID: a.EventID, Revision: a.Revision, PartIndex: a.PartIndex, Start: a.SliceStart, End: a.SliceEnd})
			if err != nil || q.Text != string(whole[a.SliceStart:a.SliceEnd]) {
				t.Fatalf("alias %s does not resolve: %v", a.Alias, err)
			}
			n++
		}
	}
	if n < 10 {
		t.Fatalf("only %d aliases checked", n)
	}
}
