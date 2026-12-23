package sqlite

import (
	"slices"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestHeapInputSumsExactSpansAcrossSlotRotation(t *testing.T) {
	f := newFx(t)
	forty := strings.Repeat("Я", 40)
	half := strings.Repeat("я", 20)
	f.imp("a", "1", map[string][]string{"first": {half, half}})
	f.imp("a", "2", map[string][]string{"second": {forty}})
	f.imp("a", "3", map[string][]string{"short": {strings.Repeat("x", 39) + "9_"}})
	f.imp("a", "4", map[string][]string{"stale": {forty}, "tool": {forty}})
	_, err := f.s.db.Exec(`UPDATE event_revisions SET body=json_set(body,'$.ordinal',CASE event_id WHEN 'a/second' THEN 1 WHEN 'a/first' THEN 2 ELSE 3 END)`)
	if err != nil {
		t.Fatal(err)
	}
	p, e := f.proj().ID, f.emb(false).ID
	docs := []model.IndexDocument{f.doc("a", "first", p, half, 1, half), f.doc("a", "first", p, half, 1, half), f.doc("a", "second", p, forty, 1, forty), f.doc("a", "short", p, strings.Repeat("x", 39)+"9_", 1, strings.Repeat("x", 39)+"9_"), f.doc("a", "stale", p, forty, 1, forty)}
	docs = append(docs, f.doc("a", "tool", p, forty, 1, forty))
	docs[1].SourceSpans[0].PartIndex = 1
	docs[1].ID = model.IndexDocumentID(docs[1])
	var ids []string
	for _, d := range docs {
		ids = append(ids, d.ID)
	}
	seal := model.Seal{ScanComplete: true, Documents: 6, Vectors: 6, RetainSpare: true, EmbeddingInputPolicy: "test/1"}
	var active string
	for range 3 {
		m := f.begin("a", model.GenerationVector, p, e)
		if err := f.s.PutDocuments(f.ctx, owner, "a", m.ID, docs); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, ids, [][]float32{{1, 2, 0}, {2, -1, 3}, {0, 0, 1}, {1, 0, 0}, {0, 1, 0}, {1, 0, 0}}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, active, seal); err != nil {
			t.Fatal(err)
		}
		active = m.ID
	}
	delta, _, err := f.s.BeginEvidenceDelta(f.ctx, owner, model.BuildRequest{SpaceID: "a", Kind: model.GenerationVector, ExpectedActive: active}, p, e, "test/1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", delta.ID, active, seal); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec(`UPDATE event_revisions SET body=json_set(body,'$.parts[0].kind','tool_result') WHERE event_id='a/tool'`); err != nil {
		t.Fatal(err)
	}
	f.imp("a", "5", map[string][]string{"stale": {"edited"}})
	in, err := f.s.BeginHeapInput(f.ctx, owner, "a", "C8-test")
	if err != nil {
		t.Fatal(err)
	}
	if in.VectorGeneration != delta.ID || in.Draft == "" || in.Dimension != 3 || !slices.Equal(in.Vectors, refs("second", "first")) || !slices.Equal(in.Short, refs("short")) || !slices.Equal(in.Providers, []string{"fix", "fix"}) || !slices.Equal(in.Data, []float32{0, 0, 1, 3, 1, 3}) {
		t.Fatalf("export mismatch: %+v", in)
	}
}
