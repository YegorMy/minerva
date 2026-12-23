package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

var owner = model.Auth{Principal: "owner", Owner: true}

type fx struct {
	t    *testing.T
	s    *Store
	root string
	ctx  context.Context
	n    int
}

func newFx(t *testing.T) *fx {
	t.Helper()
	root := filepath.Join(t.TempDir(), "data")
	f := &fx{t: t, root: root, ctx: context.Background()}
	f.open()
	t.Cleanup(func() {
		if f.s != nil {
			f.s.Close()
		}
	})
	return f
}

func (f *fx) open(gates ...policy.Gate) {
	f.t.Helper()
	b, err := blobfs.New(filepath.Join(f.root, "blobs"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.s, err = Open(f.ctx, f.root, b, gates...)
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) reopen() {
	f.t.Helper()
	if err := f.s.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.open()
}

// imp imports events (key -> text parts) of one conversation into space under artifact art.
func (f *fx) imp(space, art string, events map[string][]string) model.ImportReceipt {
	f.t.Helper()
	a := app.Artifact{ID: art, SpaceID: space, Digest: hexSHA("d-" + art), Blob: hexSHA("s-"+space) + "/" + hexSHA("b-"+art)}
	run, err := f.s.BeginImport(f.ctx, owner, space, "fix", "o", "fp", []app.Artifact{a})
	if err != nil {
		f.t.Fatal(err)
	}
	conv := "conv-" + space
	batch := app.Batch{Conversations: []model.Conversation{{ID: conv, SpaceID: space, Provider: "fix", Origin: "o", ExternalID: "x", Title: "t"}}}
	i := 0
	for key, parts := range events {
		i++
		e := model.Event{ID: space + "/" + key, ConversationID: conv, ExternalID: key, Role: "user", Kind: "message", Ordinal: int64(i), ArtifactID: art, Locator: "l:" + key, Raw: []byte(`{}`)}
		for _, p := range parts {
			e.Parts = append(e.Parts, model.Part{Kind: "text", Text: p})
		}
		batch.Events = append(batch.Events, e)
	}
	r, err := f.s.CommitBatch(f.ctx, owner, run, space, batch)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.FinishImport(f.ctx, owner, run, space, "completed", 0); err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fx) wm() (int64, int64) {
	f.t.Helper()
	c, k, err := f.s.Watermarks(f.ctx, owner, "a")
	if err != nil {
		f.t.Fatal(err)
	}
	return c, k
}

func (f *fx) proj() model.ProjectionProfile {
	f.t.Helper()
	p := model.ProjectionProfile{Name: "p", Version: "1", Tokenizer: "t@1", Normalizer: "n@1", Stemmers: []string{}, Chunker: "c@1", Params: model.ProjectionParams{MaxChunkBytes: 100}}
	p.ID = model.ProjectionProfileID(p)
	if err := f.s.PutProjectionProfile(f.ctx, owner, p); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fx) emb(norm bool) model.EmbeddingProfile {
	f.t.Helper()
	p := model.EmbeddingProfile{Provider: "fake", Model: "m", ModelRevision: "1", Dimensions: 3, Metric: "cosine", Normalized: norm, Tokenizer: "t", MaxTokens: 10}
	p.ID = model.EmbeddingProfileID(p)
	if err := f.s.PutEmbeddingProfile(f.ctx, owner, p); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fx) begin(space string, kind model.GenerationKind, pid, eid string) model.GenerationManifest {
	f.t.Helper()
	m, err := f.s.BeginGeneration(f.ctx, owner, space, kind, pid, eid)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// doc builds a valid whole-part document over part 0 of event space/key with its current revision.
func (f *fx) doc(space, key, pid, text string, rev int64, lex string) model.IndexDocument {
	d := model.IndexDocument{
		SourceSpans:         []model.SpanRef{{EventID: space + "/" + key, Revision: rev, PartIndex: 0, Start: 0, End: len(text)}},
		ProjectionProfileID: pid, LexicalText: lex, LexicalSHA256: hexSHA(lex), SourceSHA256: hexSHA(text),
	}
	d.ID = model.IndexDocumentID(d)
	return d
}

func seal(d, v int64) model.Seal { return model.Seal{ScanComplete: true, Documents: d, Vectors: v} }

func is(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v want %v", what, err, want)
	}
}

func count(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMigrationV3ToV4KeepsDataAndWatermarks(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations.Ordered[:3] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('c','sp','f','o','x','kept','')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	b, _ := blobfs.New(filepath.Join(root, "blobs"))
	s, err := Open(ctx, root, b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	var title string
	s.db.QueryRow("PRAGMA user_version").Scan(&v)
	s.db.QueryRow("SELECT title FROM conversations").Scan(&title)
	if v != migrations.Version || title != "kept" {
		t.Fatalf("v=%d title=%q", v, title)
	}
	if c, k, err := s.Watermarks(ctx, owner, "a"); err != nil || c != 0 || k != 0 {
		t.Fatalf("wm %d %d %v", c, k, err)
	}
}

func TestWatermarksFollowImportAndDelete(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"hello"}})
	if c, k := f.wm(); c != 1 || k != 0 {
		t.Fatalf("create: %d %d", c, k)
	}
	if r := f.imp("a", "art1", map[string][]string{"e1": {"hello"}}); r.Unchanged != 1 {
		t.Fatalf("receipt %+v", r)
	}
	if c, _ := f.wm(); c != 1 {
		t.Fatalf("unchanged moved corpus: %d", c)
	}
	f.imp("a", "art1", map[string][]string{"e1": {"hello again"}})
	if c, _ := f.wm(); c != 2 {
		t.Fatalf("revise: %d", c)
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	if c, k := f.wm(); c != 2 || k != 1 {
		t.Fatalf("delete: %d %d", c, k)
	}
	f.reopen() // journal replay must not move control again
	if _, k := f.wm(); k != 1 {
		t.Fatalf("replay moved control: %d", k)
	}
}

func TestLexicalBuildScanPublishQuery(t *testing.T) {
	f := newFx(t)
	big := strings.Repeat("x", 400)
	f.imp("a", "art", map[string][]string{"e1": {"alpha beta"}, "e2": {"gamma delta"}, "e3": {big}, "e4": {"epsilon"}, "e5": {"zeta"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")

	// MaxItems paging.
	var all []model.SourcePart
	cur := model.SourceCursor{}
	pages := 0
	for {
		b, err := f.s.ScanSources(f.ctx, owner, "a", cur, model.ScanLimits{MaxItems: 2, MaxBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		all = append(all, b.Items...)
		if b.Next == nil {
			break
		}
		cur = *b.Next
	}
	if len(all) != 5 || pages != 3 {
		t.Fatalf("items=%d pages=%d", len(all), pages)
	}
	// MaxBytes paging with an oversized event.
	var over, seen int
	cur = model.SourceCursor{}
	for {
		b, err := f.s.ScanSources(f.ctx, owner, "a", cur, model.ScanLimits{MaxItems: 10, MaxBytes: 300})
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Items) == 0 {
			t.Fatal("empty batch")
		}
		for _, it := range b.Items {
			seen++
			if it.Oversized {
				over++
				if len(it.Parts) != 0 {
					t.Fatalf("oversized item %+v", it)
				}
			} else if len(it.Parts) == 0 {
				t.Fatal("missing parts")
			}
		}
		if b.Next == nil {
			break
		}
		cur = *b.Next
	}
	if seen != 5 || over != 1 {
		t.Fatalf("seen=%d over=%d", seen, over)
	}

	docs := []model.IndexDocument{f.doc("a", "e1", p.ID, "alpha beta", 1, "alpha beta"), f.doc("a", "e2", p.ID, "gamma delta", 1, "gamma delta")}
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs[:1]); err != nil {
		t.Fatalf("idempotent put: %v", err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(2, 0)); err != nil {
		t.Fatal(err)
	}
	act, err := f.s.ActiveGeneration(f.ctx, owner, "a", model.GenerationLexical)
	if err != nil || act.ID != g.ID || act.State != model.GenerationReady || act.Documents == nil || *act.Documents != 2 || act.ReadyAt == nil {
		t.Fatalf("active %+v %v", act, err)
	}
	page, err := f.s.QueryLexical(f.ctx, owner, "a", g.ID, "gamma nothing \"quoted", 5)
	if err != nil || len(page.Hits) != 1 || page.Hits[0].DocID != docs[1].ID || page.Hits[0].Rank != 1 || !page.Exhausted {
		t.Fatalf("query %+v %v", page, err)
	}
	if page.Hits[0].Spans[0].EventID != "a/e2" {
		t.Fatalf("spans %+v", page.Hits[0].Spans)
	}
	_, err = f.s.QueryLexical(f.ctx, owner, "a", g.ID, "   ", 5)
	is(t, err, model.ErrInvalid, "empty query")
	// Ready is immutable.
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{f.doc("a", "e4", p.ID, "epsilon", 1, "epsilon")}), model.ErrConflict, "put into ready")
}

func TestPublishConsistency(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"alpha"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{f.doc("a", "e1", p.ID, "alpha", 1, "alpha")}); err != nil {
		t.Fatal(err)
	}
	is(t, f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "other", seal(1, 0)), model.ErrConflict, "wrong expectedActive")
	is(t, f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(2, 0)), model.ErrConflict, "count mismatch")
	is(t, f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", model.Seal{Documents: 1}), model.ErrInvalid, "scan incomplete")
	is(t, f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 1)), model.ErrInvalid, "lexical with vectors")
	f.imp("a", "art2", map[string][]string{"e9": {"new"}})
	is(t, f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 0)), model.ErrConflict, "import between begin and publish")
	if _, err := f.s.ActiveGeneration(f.ctx, owner, "a", model.GenerationLexical); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("active changed: %v", err)
	}
	// Empty corpus with zero counts is valid.
	g2 := f.begin("a", model.GenerationLexical, p.ID, "")
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g2.ID, "", seal(0, 0)); err != nil {
		t.Fatal(err)
	}
	g3 := f.begin("a", model.GenerationLexical, p.ID, "")
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g3.ID, g2.ID, seal(0, 0)); err != nil {
		t.Fatal(err)
	}
	m, _ := f.s.OpenGeneration(f.ctx, owner, "a", g2.ID)
	if m.State != model.GenerationRetired {
		t.Fatalf("previous active state %s", m.State)
	}
}

func TestLateWritesAfterDeleteOrRevision(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"alpha"}})
	f.imp("a", "art-b", map[string][]string{"e2": {"beta"}})
	p, e := f.proj(), f.emb(true)
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art"); err != nil {
		t.Fatal(err)
	}
	good := f.doc("a", "e2", p.ID, "beta", 1, "beta")
	err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{good, f.doc("a", "e1", p.ID, "alpha", 1, "alpha")})
	is(t, err, model.ErrDeleted, "deleted source")
	if n := count(t, f.s, "SELECT count(*) FROM index_documents"); n != 0 {
		t.Fatalf("batch not atomic: %d docs", n)
	}
	// Stale revision after a changed re-import.
	f.imp("a", "art-b", map[string][]string{"e2": {"beta two"}})
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{good}), model.ErrConflict, "stale revision")
	// Bad digests and ids.
	bad := f.doc("a", "e2", p.ID, "beta two", 2, "beta")
	bad.SourceSHA256 = hexSHA("nope")
	bad.ID = model.IndexDocumentID(bad)
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{bad}), model.ErrInvalid, "source digest")
	wrongID := f.doc("a", "e2", p.ID, "beta two", 2, "beta")
	wrongID.ID = "x"
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{wrongID}), model.ErrInvalid, "document id")

	// Deletion between PutDocuments and PutVectors.
	f.imp("a", "art-c", map[string][]string{"e3": {"gamma"}, "e4": {"delta"}})
	vg := f.begin("a", model.GenerationVector, p.ID, e.ID)
	d3, d4 := f.doc("a", "e3", p.ID, "gamma", 1, "gamma"), f.doc("a", "e4", p.ID, "delta", 1, "delta")
	if err := f.s.PutDocuments(f.ctx, owner, "a", vg.ID, []model.IndexDocument{d3, d4}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art-c"); err != nil {
		t.Fatal(err)
	}
	err = f.s.PutVectors(f.ctx, owner, "a", vg.ID, []string{d3.ID}, [][]float32{{1, 0, 0}})
	is(t, err, model.ErrNotFound, "vector for purged doc")
	if n := count(t, f.s, "SELECT count(*) FROM "+vecTable(vg.ID)); n != 0 {
		t.Fatalf("vec rows %d", n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_documents WHERE generation_id=?", vg.ID); n != 0 {
		t.Fatalf("docs %d", n)
	}
}

func TestDeletionPurgesReadyGenerations(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art-1", map[string][]string{"e1": {"alpha"}})
	f.imp("a", "art-2", map[string][]string{"e2": {"beta"}})
	p, e := f.proj(), f.emb(true)
	lg := f.begin("a", model.GenerationLexical, p.ID, "")
	vg := f.begin("a", model.GenerationVector, p.ID, e.ID)
	d1, d2 := f.doc("a", "e1", p.ID, "alpha", 1, "alpha"), f.doc("a", "e2", p.ID, "beta", 1, "beta")
	for _, g := range []string{lg.ID, vg.ID} {
		if err := f.s.PutDocuments(f.ctx, owner, "a", g, []model.IndexDocument{d1, d2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", vg.ID, []string{d1.ID, d2.ID}, [][]float32{{1, 0, 0}, {0, 1, 0}}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{lg.ID, vg.ID} {
		v := int64(0)
		if g == vg.ID {
			v = 2
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", g, "", seal(2, v)); err != nil {
			t.Fatal(err)
		}
	}
	span := d1.SourceSpans[0]
	if ok, err := f.s.FilterCurrent(f.ctx, owner, "a", []model.SpanRef{span}); err != nil || !ok[0] {
		t.Fatalf("filter before: %v %v", ok, err)
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art-1"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_documents"); n != 2 {
		t.Fatalf("docs %d (want only e2 in both)", n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_document_spans WHERE event_id='a/e1'"); n != 0 {
		t.Fatal("spans remain")
	}
	if n := count(t, f.s, "SELECT count(*) FROM "+ftsTable(lg.ID)+" WHERE "+ftsTable(lg.ID)+" MATCH 'alpha'"); n != 0 {
		t.Fatal("fts remains")
	}
	if n := count(t, f.s, "SELECT count(*) FROM "+vecTable(vg.ID)); n != 1 {
		t.Fatalf("vec rows %d", n)
	}
	page, err := f.s.QueryLexical(f.ctx, owner, "a", lg.ID, "alpha beta", 5)
	if err != nil || len(page.Hits) != 1 || page.Hits[0].DocID != d2.ID {
		t.Fatalf("lexical after delete %+v %v", page, err)
	}
	vp, err := f.s.QueryVectors(f.ctx, owner, "a", vg.ID, []float32{1, 0, 0}, 5)
	if err != nil || len(vp.Hits) != 1 || vp.Hits[0].DocID != d2.ID {
		t.Fatalf("vectors after delete %+v %v", vp, err)
	}
	if ok, err := f.s.FilterCurrent(f.ctx, owner, "a", []model.SpanRef{span, {EventID: "nope", Revision: 1, Start: 0, End: 1}, {}}); err != nil || ok[0] || ok[1] || ok[2] {
		t.Fatalf("filter after: %v %v", ok, err)
	}
}

func TestVectorBuildAndValidation(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"aaa"}, "e2": {"bbb"}, "e3": {"ccc"}})
	p, e := f.proj(), f.emb(true)
	g := f.begin("a", model.GenerationVector, p.ID, e.ID)
	_, err := f.s.BeginGeneration(f.ctx, owner, "a", model.GenerationLexical, p.ID, e.ID)
	is(t, err, model.ErrInvalid, "lexical with embedding")
	_, err = f.s.BeginGeneration(f.ctx, owner, "a", model.GenerationVector, p.ID, "")
	is(t, err, model.ErrInvalid, "vector without embedding")
	var ds []model.IndexDocument
	for k, txt := range map[string]string{"e1": "aaa", "e2": "bbb", "e3": "ccc"} {
		ds = append(ds, f.doc("a", k, p.ID, txt, 1, txt))
	}
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, ds); err != nil {
		t.Fatal(err)
	}
	byText := map[string]string{}
	for _, d := range ds {
		byText[d.LexicalText] = d.ID
	}
	put := func(id string, v []float32) error {
		return f.s.PutVectors(f.ctx, owner, "a", g.ID, []string{id}, [][]float32{v})
	}
	nan := float32(0)
	nan = nan / nan
	is(t, put(byText["aaa"], []float32{1, 0}), model.ErrInvalid, "dims")
	is(t, put(byText["aaa"], []float32{nan, 0, 0}), model.ErrInvalid, "nan")
	is(t, put(byText["aaa"], []float32{float32(math.Inf(1)), 0, 0}), model.ErrInvalid, "inf")
	is(t, put(byText["aaa"], []float32{0, 0, 0}), model.ErrInvalid, "zero")
	is(t, put(byText["aaa"], []float32{2, 0, 0}), model.ErrInvalid, "not normalized")
	is(t, f.s.PutVectors(f.ctx, owner, "a", g.ID, []string{"x"}, nil), model.ErrInvalid, "length mismatch")
	is(t, put("missing", []float32{1, 0, 0}), model.ErrNotFound, "unknown doc")
	if err := put(byText["aaa"], []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := put(byText["aaa"], []float32{1, 0, 0}); err != nil {
		t.Fatalf("identical re-put: %v", err)
	}
	is(t, put(byText["aaa"], []float32{0, 1, 0}), model.ErrConflict, "different re-put")
	if err := put(byText["bbb"], []float32{0, 1, 0}); err != nil {
		t.Fatal(err)
	}
	is(t, f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(3, 2)), model.ErrConflict, "missing vector at publish")
	if err := put(byText["ccc"], []float32{0.6, 0.8, 0}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(3, 3)); err != nil {
		t.Fatal(err)
	}
	page, err := f.s.QueryVectors(f.ctx, owner, "a", g.ID, []float32{1, 0, 0}, 3)
	if err != nil || len(page.Hits) != 3 || page.Hits[0].DocID != byText["aaa"] || page.Hits[1].DocID != byText["ccc"] || page.Hits[2].DocID != byText["bbb"] || page.Exhausted {
		t.Fatalf("order %+v %v", page, err)
	}
	page, _ = f.s.QueryVectors(f.ctx, owner, "a", g.ID, []float32{1, 0, 0}, 10)
	if !page.Exhausted || len(page.Hits) != 3 {
		t.Fatalf("exhausted %+v", page)
	}
	_, err = f.s.QueryVectors(f.ctx, owner, "a", g.ID, []float32{1, 0}, 3)
	is(t, err, model.ErrInvalid, "query dims")
}

func TestGenerationIsolation(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"aaa"}, "e2": {"bbb"}, "e3": {"ccc"}})
	p, e := f.proj(), f.emb(true)
	mk := func(kind model.GenerationKind, eid, active string, keys map[string]string, vecs map[string][]float32) model.GenerationManifest {
		g := f.begin("a", kind, p.ID, eid)
		var docs []model.IndexDocument
		var ids []string
		var vs [][]float32
		for k, txt := range keys {
			d := f.doc("a", k, p.ID, txt, 1, "word")
			docs = append(docs, d)
			ids = append(ids, d.ID)
			vs = append(vs, vecs[k])
		}
		if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs); err != nil {
			t.Fatal(err)
		}
		nv := int64(0)
		if kind == model.GenerationVector {
			nv = int64(len(docs))
			if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, ids, vs); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, active, seal(int64(len(docs)), nv)); err != nil {
			t.Fatal(err)
		}
		return g
	}
	// A (retired later) holds one far/weak doc; B holds many closer/stronger ones.
	la := mk(model.GenerationLexical, "", "", map[string]string{"e1": "aaa"}, nil)
	va := mk(model.GenerationVector, e.ID, "", map[string]string{"e1": "aaa"}, map[string][]float32{"e1": {0, 0, 1}})
	lb := mk(model.GenerationLexical, "", la.ID, map[string]string{"e2": "bbb", "e3": "ccc"}, nil)
	vb := mk(model.GenerationVector, e.ID, va.ID, map[string]string{"e2": "bbb", "e3": "ccc"}, map[string][]float32{"e2": {1, 0, 0}, "e3": {0.6, 0.8, 0}})
	for _, g := range []string{la.ID, va.ID} {
		if m, _ := f.s.OpenGeneration(f.ctx, owner, "a", g); m.State != model.GenerationRetired {
			t.Fatalf("state %s", m.State)
		}
	}
	lp, err := f.s.QueryLexical(f.ctx, owner, "a", la.ID, "word", 1)
	if err != nil || len(lp.Hits) != 1 || lp.Hits[0].Spans[0].EventID != "a/e1" {
		t.Fatalf("lexical A %+v %v", lp, err)
	}
	lp, _ = f.s.QueryLexical(f.ctx, owner, "a", lb.ID, "word", 10)
	if len(lp.Hits) != 2 {
		t.Fatalf("lexical B %+v", lp)
	}
	vp, err := f.s.QueryVectors(f.ctx, owner, "a", va.ID, []float32{1, 0, 0}, 1)
	if err != nil || len(vp.Hits) != 1 || vp.Hits[0].Spans[0].EventID != "a/e1" {
		t.Fatalf("vector A %+v %v", vp, err)
	}
	vp, _ = f.s.QueryVectors(f.ctx, owner, "a", vb.ID, []float32{1, 0, 0}, 1)
	if len(vp.Hits) != 1 || vp.Hits[0].Spans[0].EventID != "a/e2" {
		t.Fatalf("vector B %+v", vp)
	}
	// Kind mismatch is not substituted.
	_, err = f.s.QueryLexical(f.ctx, owner, "a", va.ID, "word", 1)
	is(t, err, model.ErrConflict, "kind mismatch")
}

func TestSpaceScope(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art-a", map[string][]string{"e1": {"alpha"}})
	f.imp("b", "art-b", map[string][]string{"e1": {"other"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{f.doc("b", "e1", p.ID, "other", 1, "other")}), model.ErrNotFound, "foreign span")
	is(t, f.s.PutDocuments(f.ctx, owner, "b", g.ID, nil), model.ErrConflict, "foreign generation")
	d := f.doc("a", "e1", p.ID, "alpha", 1, "alpha")
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 0)); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.QueryLexical(f.ctx, owner, "b", g.ID, "alpha", 1)
	is(t, err, model.ErrConflict, "query from other space")
	_, err = f.s.OpenGeneration(f.ctx, owner, "b", g.ID)
	is(t, err, model.ErrConflict, "open from other space")
	if ok, _ := f.s.FilterCurrent(f.ctx, owner, "b", []model.SpanRef{d.SourceSpans[0]}); ok[0] {
		t.Fatal("span of space a visible in b")
	}
	b, err := f.s.ScanSources(f.ctx, owner, "b", model.SourceCursor{}, model.ScanLimits{MaxItems: 10, MaxBytes: 100})
	if err != nil || len(b.Items) != 1 || b.Items[0].SpaceID != "b" {
		t.Fatalf("scan b %+v %v", b, err)
	}
}

func TestInterruptedBuildFailsOnOpen(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"alpha"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	f.reopen()
	m, err := f.s.OpenGeneration(f.ctx, owner, "a", g.ID)
	if err != nil || m.State != model.GenerationFailed || m.FailReason != "interrupted" {
		t.Fatalf("%+v %v", m, err)
	}
	is(t, f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(0, 0)), model.ErrConflict, "publish interrupted")
}

func TestFailAndDeleteGeneration(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"alpha"}})
	p, e := f.proj(), f.emb(true)
	g := f.begin("a", model.GenerationVector, p.ID, e.ID)
	is(t, f.s.DeleteGeneration(f.ctx, owner, "a", g.ID), model.ErrConflict, "delete building")
	d := f.doc("a", "e1", p.ID, "alpha", 1, "alpha")
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, []string{d.ID}, [][]float32{{1, 0, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 1)); err != nil {
		t.Fatal(err)
	}
	is(t, f.s.FailGeneration(f.ctx, owner, "a", g.ID, "x"), model.ErrConflict, "fail ready")
	is(t, f.s.DeleteGeneration(f.ctx, owner, "a", g.ID), model.ErrConflict, "delete active")
	g2 := f.begin("a", model.GenerationVector, p.ID, e.ID)
	if err := f.s.FailGeneration(f.ctx, owner, "a", g2.ID, "source_changed"); err != nil {
		t.Fatal(err)
	}
	is(t, f.s.FailGeneration(f.ctx, owner, "a", g2.ID, "again"), model.ErrConflict, "fail failed")
	if err := f.s.PutDocuments(f.ctx, owner, "a", g2.ID, []model.IndexDocument{d}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("put into failed: %v", err)
	}
	if err := f.s.DeleteGeneration(f.ctx, owner, "a", g2.ID); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.OpenGeneration(f.ctx, owner, "a", g2.ID)
	is(t, err, model.ErrNotFound, "open deleted")
	if n := count(t, f.s, "SELECT count(*) FROM sqlite_master WHERE name=?", vecTable(g2.ID)); n != 0 {
		t.Fatal("vec table not dropped")
	}
	// Retire g by publishing a replacement, then delete it with its data.
	g3 := f.begin("a", model.GenerationVector, p.ID, e.ID)
	if err := f.s.PutDocuments(f.ctx, owner, "a", g3.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", g3.ID, []string{d.ID}, [][]float32{{1, 0, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g3.ID, g.ID, seal(1, 1)); err != nil {
		t.Fatal(err)
	}
	if err := f.s.DeleteGeneration(f.ctx, owner, "a", g.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_documents WHERE generation_id=?", g.ID); n != 0 {
		t.Fatal("docs remain")
	}
	if n := count(t, f.s, "SELECT count(*) FROM sqlite_master WHERE name=?", ftsTable(g.ID)); n != 0 {
		t.Fatal("fts table remains")
	}
	if n := count(t, f.s, "SELECT count(*) FROM sqlite_master WHERE name=?", vecTable(g.ID)); n != 0 {
		t.Fatal("vec table not dropped")
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_documents WHERE generation_id=?", g3.ID); n != 1 {
		t.Fatal("other generation lost docs")
	}
}

func TestProfiles(t *testing.T) {
	f := newFx(t)
	p := f.proj()
	noID := p
	noID.ID = ""
	is(t, f.s.PutProjectionProfile(f.ctx, owner, noID), model.ErrInvalid, "missing id")
	bad := p
	bad.ID = "wrong"
	is(t, f.s.PutProjectionProfile(f.ctx, owner, bad), model.ErrInvalid, "wrong id")
	if err := f.s.PutProjectionProfile(f.ctx, owner, p); err != nil {
		t.Fatalf("idempotent: %v", err)
	}
	// Same ID, different spec: a different stored spec for that ID cannot come through the API,
	// so corrupt the stored row to prove the guard.
	if _, err := f.s.db.Exec("UPDATE projection_profiles SET spec='{}' WHERE id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	is(t, f.s.PutProjectionProfile(f.ctx, owner, p), model.ErrConflict, "different spec")
	e := f.emb(true)
	got, err := f.s.OpenEmbeddingProfile(f.ctx, owner, "a", e.ID)
	if err != nil || got.ID != e.ID || got.Dimensions != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	_, err = f.s.OpenProjectionProfile(f.ctx, owner, "a", "nope")
	is(t, err, model.ErrNotFound, "missing profile")
	_, err = f.s.BeginGeneration(f.ctx, owner, "a", model.GenerationLexical, "nope", "")
	is(t, err, model.ErrNotFound, "begin unknown profile")
}

func TestIndexPolicy(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"alpha"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	reader := model.Auth{Principal: "reader", Spaces: []string{"a"}}
	writer := model.Auth{Principal: "w", Spaces: []string{"a"}, Writable: true}
	other := model.Auth{Principal: "o", Spaces: []string{"b"}}
	for name, err := range map[string]error{
		"reader begin": func() error {
			_, e := f.s.BeginGeneration(f.ctx, reader, "a", model.GenerationLexical, p.ID, "")
			return e
		}(),
		"writer begin": func() error {
			_, e := f.s.BeginGeneration(f.ctx, writer, "a", model.GenerationLexical, p.ID, "")
			return e
		}(),
		"writer put":     f.s.PutDocuments(f.ctx, writer, "a", g.ID, nil),
		"writer publish": f.s.PublishGeneration(f.ctx, writer, "a", g.ID, "", seal(0, 0)),
		"writer fail":    f.s.FailGeneration(f.ctx, writer, "a", g.ID, "x"),
		"writer delete":  f.s.DeleteGeneration(f.ctx, writer, "a", g.ID),
		"writer vectors": f.s.PutVectors(f.ctx, writer, "a", g.ID, nil, nil),
		"writer profile": f.s.PutProjectionProfile(f.ctx, writer, p),
	} {
		is(t, err, model.ErrDenied, name)
	}
	if _, err := f.s.OpenGeneration(f.ctx, reader, "a", g.ID); err != nil {
		t.Fatalf("reader open: %v", err)
	}
	if _, err := f.s.ScanSources(f.ctx, reader, "a", model.SourceCursor{}, model.ScanLimits{MaxItems: 1, MaxBytes: 10}); err != nil {
		t.Fatalf("reader scan: %v", err)
	}
	_, err := f.s.OpenGeneration(f.ctx, other, "a", g.ID)
	is(t, err, model.ErrDenied, "other space open")
	_, err = f.s.ScanSources(f.ctx, other, "a", model.SourceCursor{}, model.ScanLimits{MaxItems: 1, MaxBytes: 10})
	is(t, err, model.ErrDenied, "other space scan")
	_, err = f.s.QueryLexical(f.ctx, other, "a", g.ID, "x", 1)
	is(t, err, model.ErrDenied, "other space query")
	_, err = f.s.FilterCurrent(f.ctx, other, "a", nil)
	is(t, err, model.ErrDenied, "other space filter")
}

func TestLexicalRanksIndependentOfOtherGenerations(t *testing.T) {
	f := newFx(t)
	ev := map[string][]string{"e1": {"cat dog"}, "e2": {"cat cat bird"}, "e3": {"fish"}}
	for i := 0; i < 30; i++ {
		ev[fmt.Sprintf("m%02d", i)] = []string{"cat"}
	}
	f.imp("a", "art", ev)
	p := f.proj()
	build := func(keys []string, active string) model.GenerationManifest {
		g := f.begin("a", model.GenerationLexical, p.ID, "")
		var docs []model.IndexDocument
		for _, k := range keys {
			docs = append(docs, f.doc("a", k, p.ID, ev[k][0], 1, ev[k][0]))
		}
		if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, active, seal(int64(len(docs)), 0)); err != nil {
			t.Fatal(err)
		}
		return g
	}
	a := build([]string{"e1", "e2", "e3"}, "")
	before, err := f.s.QueryLexical(f.ctx, owner, "a", a.ID, "cat dog", 10)
	if err != nil || len(before.Hits) != 2 {
		t.Fatalf("%+v %v", before, err)
	}
	keys := []string{"e1", "e2", "e3"}
	for k := range ev {
		if strings.HasPrefix(k, "m") {
			keys = append(keys, k)
		}
	}
	build(keys, a.ID)
	after, err := f.s.QueryLexical(f.ctx, owner, "a", a.ID, "cat dog", 10)
	if err != nil || len(after.Hits) != len(before.Hits) {
		t.Fatalf("%+v %v", after, err)
	}
	for i := range before.Hits {
		if before.Hits[i].DocID != after.Hits[i].DocID || before.Hits[i].Rank != after.Hits[i].Rank {
			t.Fatalf("ranking changed at %d: %+v vs %+v", i, before.Hits[i], after.Hits[i])
		}
	}
}

func (f *fx) reopenGate(g policy.Gate) {
	f.t.Helper()
	if err := f.s.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.open(g)
}

func TestPerEventReadPolicy(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"alpha"}, "e2": {"beta"}, "e3": {"gamma"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	deny := false
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.SourceRead && r.ObjectID == "a/e2" {
			return errors.New("no")
		}
		return nil
	}))
	// The interrupted build is failed on reopen; build a fresh one.
	g = f.begin("a", model.GenerationLexical, p.ID, "")
	lim := model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20}
	if b, err := f.s.ScanSources(f.ctx, owner, "a", model.SourceCursor{}, lim); err != nil || len(b.Items) != 3 {
		t.Fatalf("allowed scan %v %v", b, err)
	}
	d1, d2 := f.doc("a", "e1", p.ID, "alpha", 1, "alpha"), f.doc("a", "e2", p.ID, "beta", 1, "beta")
	deny = true
	b, err := f.s.ScanSources(f.ctx, owner, "a", model.SourceCursor{}, lim)
	is(t, err, model.ErrDenied, "scan with denied event")
	if len(b.Items) != 0 {
		t.Fatal("text returned with denial")
	}
	if b, err := f.s.ScanSources(f.ctx, owner, "a", model.SourceCursor{AfterEventID: "a/e2"}, lim); err != nil || len(b.Items) != 1 {
		t.Fatalf("page without denied event %v %v", b, err)
	}
	ok, err := f.s.FilterCurrent(f.ctx, owner, "a", []model.SpanRef{d1.SourceSpans[0], d2.SourceSpans[0]})
	if err != nil || !ok[0] || ok[1] {
		t.Fatalf("filter %v %v", ok, err)
	}
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d1, d2}), model.ErrDenied, "put denied span")
	if n := count(t, f.s, "SELECT count(*) FROM index_documents"); n != 0 {
		t.Fatal("batch not atomic")
	}
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d1}); err != nil {
		t.Fatalf("unaffected event: %v", err)
	}
}

func TestScanLimitsAndOversizedBodyNeverDecoded(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"aa"}, "e2": {strings.Repeat("z", 200)}, "e3": {"cc"}})
	lim := func(i int, b int64) model.ScanLimits { return model.ScanLimits{MaxItems: i, MaxBytes: b} }
	for _, l := range []model.ScanLimits{lim(0, 10), lim(10001, 10), lim(1, 0), lim(1, 256<<20+1)} {
		_, err := f.s.ScanSources(f.ctx, owner, "a", model.SourceCursor{}, l)
		is(t, err, model.ErrInvalid, "caps")
	}
	if _, err := f.s.ScanSources(f.ctx, owner, "a", model.SourceCursor{}, lim(10000, 256<<20)); err != nil {
		t.Fatalf("max caps: %v", err)
	}
	// Corrupt the oversized event's stored body: it must not be loaded or decoded.
	if _, err := f.s.db.Exec(`UPDATE event_revisions SET body='{corrupt'||hex(zeroblob(400)) WHERE event_id='a/e2'`); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	cur := model.SourceCursor{}
	for {
		b, err := f.s.ScanSources(f.ctx, owner, "a", cur, lim(10, 300))
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		for _, it := range b.Items {
			if it.Oversized {
				kinds = append(kinds, "over:"+it.Ref.EventID)
				if len(it.Parts) != 0 {
					t.Fatal("oversized item has parts")
				}
			} else {
				kinds = append(kinds, it.Ref.EventID)
			}
		}
		if b.Next == nil {
			break
		}
		cur = *b.Next
	}
	if strings.Join(kinds, ",") != "a/e1,over:a/e2,a/e3" && strings.Join(kinds, ",") != "a/e1,a/e3,over:a/e2" {
		t.Fatalf("items %v", kinds)
	}
	if kinds[0] != "a/e1" || len(kinds) != 3 || kinds[1] != "over:a/e2" || kinds[2] != "a/e3" {
		t.Fatalf("order %v", kinds)
	}
}

func TestProjectionProfileNilStemmersIdempotent(t *testing.T) {
	f := newFx(t)
	p := model.ProjectionProfile{Name: "p", Version: "1", Tokenizer: "t@1", Normalizer: "n@1", Chunker: "c@1", Params: model.ProjectionParams{MaxChunkBytes: 10}}
	p.ID = model.ProjectionProfileID(p)
	if err := f.s.PutProjectionProfile(f.ctx, owner, p); err != nil {
		t.Fatal(err)
	}
	q := p
	q.Stemmers = []string{}
	if err := f.s.PutProjectionProfile(f.ctx, owner, q); err != nil {
		t.Fatalf("nil then []: %v", err)
	}
	if err := f.s.PutProjectionProfile(f.ctx, owner, p); err != nil {
		t.Fatalf("repeat nil: %v", err)
	}
}

func TestDotMetricAndQueryVectorChecks(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"aaa"}})
	p, e := f.proj(), f.emb(true)
	dot := model.EmbeddingProfile{Provider: "fake", Model: "dot", ModelRevision: "1", Dimensions: 3, Metric: "dot", Normalized: true, Tokenizer: "t", MaxTokens: 10}
	dot.ID = model.EmbeddingProfileID(dot)
	if err := f.s.PutEmbeddingProfile(f.ctx, owner, dot); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.BeginGeneration(f.ctx, owner, "a", model.GenerationVector, p.ID, dot.ID)
	is(t, err, model.ErrInvalid, "dot metric")
	g := f.begin("a", model.GenerationVector, p.ID, e.ID)
	d := f.doc("a", "e1", p.ID, "aaa", 1, "aaa")
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, []string{d.ID}, [][]float32{{1, 0, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 1)); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string][]float32{"zero": {0, 0, 0}, "non-unit": {2, 0, 0}, "dims": {1, 0}, "nan": {float32(math.NaN()), 0, 0}} {
		_, err := f.s.QueryVectors(f.ctx, owner, "a", g.ID, v, 1)
		is(t, err, model.ErrInvalid, name)
	}
}

func TestScanBudgetCountsUTF8BytesNotCharacters(t *testing.T) {
	f := newFx(t)
	text := strings.Repeat("Привет😀", 30) // 240 characters, 30*(12+4)=480 text bytes
	f.imp("a", "art", map[string][]string{"e1": {text}})
	var chars, bytes int
	if err := f.s.db.QueryRow(`SELECT length(body),length(CAST(body AS BLOB)) FROM event_revisions`).Scan(&chars, &bytes); err != nil {
		t.Fatal(err)
	}
	max := int64(chars + (bytes-chars)/2)
	if int64(chars) > max || int64(bytes) <= max {
		t.Fatalf("fixture: chars=%d bytes=%d max=%d", chars, bytes, max)
	}
	b, err := f.s.ScanSources(f.ctx, owner, "a", model.SourceCursor{}, model.ScanLimits{MaxItems: 5, MaxBytes: max})
	if err != nil || len(b.Items) != 1 || !b.Items[0].Oversized || len(b.Items[0].Parts) != 0 {
		t.Fatalf("expected oversized by bytes: %+v %v", b, err)
	}
}

func TestPutDocumentsRejectsBeliefTargets(t *testing.T) {
	for _, mode := range []string{"mixed_memory_target", "source_with_roots"} {
		t.Run(mode, func(t *testing.T) {
			f := newFx(t)
			f.imp("a", "art", map[string][]string{"e": {"source text"}, "e2": {"other text"}})
			p := f.proj()
			g := f.begin("a", model.GenerationLexical, p.ID, "")
			good := f.doc("a", "e", p.ID, "source text", 1, "source text")
			bad := f.doc("a", "e2", p.ID, "other text", 1, "other text")
			if mode == "mixed_memory_target" {
				bad.Memory = &model.MemoryRef{Kind: model.RefBelief, ID: "not-a-real-belief", Revision: 1}
			} else {
				bad.Roots = []model.EvidenceRef{{Event: &model.SourceRef{EventID: "not-a-real-root", Revision: 1}}}
			}
			bad.ID = model.IndexDocumentID(bad)
			err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{good, bad})
			if !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("mixed batch: err=%v", err)
			}
			if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{bad}); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("bad alone: err=%v", err)
			}
			if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 0)); err == nil {
				t.Fatal("published a generation whose batch was rejected: partial write")
			}
			if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{good}); err != nil {
				t.Fatalf("valid doc alone after rejected batch: %v", err)
			}
			if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 0)); err != nil {
				t.Fatal(err)
			}
			page, err := f.s.QueryLexical(f.ctx, owner, "a", g.ID, "source", 5)
			if err != nil || len(page.Hits) != 1 {
				t.Fatalf("hits=%v err=%v", page.Hits, err)
			}
		})
	}
}

func TestWriterWALPolicySurvivesReopen(t *testing.T) {
	f := newFx(t)
	for i := 0; i < 2; i++ {
		for pragma, want := range map[string]int{"wal_autocheckpoint": 1000, "journal_size_limit": 64 << 20, "synchronous": 2} {
			var got int
			if err := f.s.db.QueryRowContext(f.ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("%s after open %d: %d want %d", pragma, i, got, want)
			}
		}
		if i == 0 {
			f.reopen()
		}
	}
}

func TestDocumentBatchSupportCacheChecksEachRangeAndReloadsNextBatch(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e": {"alpha beta"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	first := f.doc("a", "e", p.ID, "alpha", 1, "alpha")
	second := f.doc("a", "e", p.ID, "beta", 1, "beta")
	second.SourceSpans[0].Start, second.SourceSpans[0].End = 6, 10
	second.ID = model.IndexDocumentID(second)
	bad := second
	bad.SourceSpans = append([]model.SpanRef(nil), second.SourceSpans...)
	bad.SourceSpans[0].End = 11
	bad.ID = model.IndexDocumentID(bad)
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{first, bad}), model.ErrInvalid, "cached source still checks range")
	if n := count(t, f.s, "SELECT count(*) FROM index_documents"); n != 0 {
		t.Fatal("invalid batch partially committed", n)
	}
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{first, second}); err != nil {
		t.Fatal(err)
	}
	f.imp("a", "art2", map[string][]string{"e": {"alpha gamma"}})
	is(t, f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{second}), model.ErrConflict, "next batch must reload current revision")
}

func TestPublicationKeepsOnlyPrecedingRetiredGeneration(t *testing.T) {
	f := newFx(t)
	p, ep := f.proj(), f.emb(true)
	publish := func(space string, kind model.GenerationKind, previous string) string {
		t.Helper()
		embedding := ""
		if kind == model.GenerationVector {
			embedding = ep.ID
		}
		g := f.begin(space, kind, p.ID, embedding)
		if err := f.s.PublishGeneration(f.ctx, owner, space, g.ID, previous, seal(0, 0)); err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	old := publish("a", model.GenerationVector, "")
	prev := publish("a", model.GenerationVector, old)
	otherSpace := publish("b", model.GenerationVector, "")
	publish("b", model.GenerationVector, otherSpace)
	otherKind := publish("a", model.GenerationLexical, "")
	publish("a", model.GenerationLexical, otherKind)
	active := publish("a", model.GenerationVector, prev)
	if count(t, f.s, "SELECT count(*) FROM generations WHERE space_id='a' AND kind='vector'") != 2 || count(t, f.s, "SELECT count(*) FROM sqlite_master WHERE name=?", vecTable(old)) != 0 {
		t.Fatal("obsolete generation or its vector table survived")
	}
	got, err := f.s.ActiveGeneration(f.ctx, owner, "a", model.GenerationVector)
	if err != nil || got.ID != active {
		t.Fatalf("active %+v %v", got, err)
	}
	for _, g := range []struct{ space, id string }{{"a", prev}, {"b", otherSpace}, {"a", otherKind}} {
		m, err := f.s.OpenGeneration(f.ctx, owner, g.space, g.id)
		if err != nil || m.State != model.GenerationRetired {
			t.Fatalf("retained generation lost: %+v %v", m, err)
		}
	}
}
