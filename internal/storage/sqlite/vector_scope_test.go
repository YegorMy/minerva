package sqlite

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestScopedVectorsBeforeTopKColdAndWarm(t *testing.T) {
	f := navFixture(t)
	p, ep := f.proj(), f.emb(false)
	g := f.begin("a", model.GenerationVector, p.ID, ep.ID)
	var docs []model.IndexDocument
	var ids []string
	var vectors [][]float32
	for i := 0; i < 523; i++ {
		event, text, v := "other", "needle other", []float32{1, 0.001, 0}
		if i >= 520 {
			event, text, v = "chosen", "needle ёж selected", []float32{0.1, float32(i - 519), 0}
		}
		label := fmt.Sprintf("chunk-%03d", i)
		d := model.IndexDocument{SourceSpans: []model.SpanRef{{EventID: event, Revision: 1, End: len(text)}}, ProjectionProfileID: p.ID,
			LexicalText: label, LexicalSHA256: hexSHA(label), SourceSHA256: hexSHA(text)}
		d.ID = model.IndexDocumentID(d)
		docs, ids, vectors = append(docs, d), append(ids, d.ID), append(vectors, v)
	}
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, ids, vectors); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(523, 523)); err != nil {
		t.Fatal(err)
	}
	lex := f.begin("a", model.GenerationLexical, p.ID, "")
	if err := f.s.PutDocuments(f.ctx, owner, "a", lex.ID, docs); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", lex.ID, "", seal(int64(len(docs)), 0)); err != nil {
		t.Fatal(err)
	}
	scoped, err := f.s.QueryScopedLexical(f.ctx, owner, "a", lex.ID, "chunk", 2, model.SourceScope{ConversationID: "c1"})
	if err != nil || len(scoped.Hits) != 2 {
		t.Fatal("scoped lexical top-k", scoped, err)
	}
	for _, h := range scoped.Hits {
		if h.Spans[0].EventID != "chosen" {
			t.Fatal("lexical candidate outside scope", h)
		}
	}
	belief := mustRemember(t, f, bw("", 0, "scope-vector", model.StatusActive, ev("chosen")))
	union := mustRemember(t, f, bw("", 0, "scope-vector-union", model.StatusActive, ev("chosen"), ev("other")))
	query := []float32{1, 0, 0}
	// Independent SQLite cosine oracle applies the conversation filter before LIMIT.
	rows, err := f.s.db.QueryContext(f.ctx, `SELECT d.id FROM `+vecTable(g.ID)+` v
 JOIN index_documents d ON d.rowid=v.doc_rowid
 JOIN index_document_spans p ON p.doc_rowid=d.rowid JOIN events e ON e.id=p.event_id
 WHERE e.conversation_id='c1' ORDER BY vec_distance_cosine(v.embedding,?),d.rowid LIMIT 2`, encodeVec(query))
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		want = append(want, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenContentReadOnly(f.ctx, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ram, err := ro.ContentRuntime(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ram.Close()
	scopes := []model.SourceScope{{ConversationID: "c1"}, {Source: &model.SourceRef{EventID: "chosen", Revision: 1}}, {Memory: &belief.Ref}, {Memory: &union.Ref, WorkspacePrefix: "/work/minerva"}}
	for warm := 0; warm < 2; warm++ {
		for _, scope := range scopes {
			page, err := ram.QueryScopedVectors(f.ctx, owner, "a", g.ID, query, 2, scope)
			var got []string
			for _, hit := range page.Hits {
				got = append(got, hit.DocID)
				if len(hit.Spans) != 1 || hit.Spans[0].EventID != "chosen" {
					t.Fatal("scope escaped", hit)
				}
			}
			if err != nil || !reflect.DeepEqual(got, want) || page.Examined != 2 || page.Exhausted {
				t.Fatalf("warm%d scope%+v: %+v want%v err%v", warm, scope, page, want, err)
			}
		}
		if warm == 0 {
			if ram.vectorRAM.slots[0] != nil {
				t.Fatal("cold scoped search loaded or cached a whole generation")
			}
			global, err := ram.QueryVectors(f.ctx, owner, "a", g.ID, query, 512)
			if err != nil || len(global.Hits) != 512 {
				t.Fatal("global query affected by temporary subset", err)
			}
			for _, h := range global.Hits {
				if h.Spans[0].EventID != "other" {
					t.Fatal("fixture did not put scoped chunks below global top-512")
				}
			}
		}
	}
	unionPage, err := ram.QueryScopedVectors(f.ctx, owner, "a", g.ID, query, 2, model.SourceScope{Memory: &union.Ref})
	if err != nil || len(unionPage.Hits) != 2 || unionPage.Hits[0].Spans[0].EventID != "other" {
		t.Fatal("memory conversation union was lost", unionPage, err)
	}
	page, err := ram.QueryScopedVectors(f.ctx, owner, "a", g.ID, query, 10, model.SourceScope{ConversationID: "c1", WorkspacePrefix: "/work/minerva-extra"})
	if err != nil || len(page.Hits) != 0 || !page.Exhausted {
		t.Fatal("empty scope fell back", page, err)
	}
	for _, scope := range []model.SourceScope{{}, {WorkspacePrefix: "/work/minerva"}, {ConversationID: "missing"}, {Source: &model.SourceRef{EventID: "chosen", Revision: 2}}} {
		if _, err := ram.QueryScopedVectors(f.ctx, owner, "a", g.ID, query, 2, scope); err == nil {
			t.Fatal("invalid anchor accepted", scope)
		}
	}
	if _, err := ram.QueryScopedVectors(f.ctx, owner, "other", g.ID, query, 2, scopes[0]); !errors.Is(err, model.ErrDenied) {
		t.Fatal("cross-space scope accepted", err)
	}
}
