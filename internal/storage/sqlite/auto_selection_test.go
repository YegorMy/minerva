package sqlite

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
)

// autoFx is an Aluna journal, two ordinary events and some foreign ones, all indexed in a lexical
// and a vector generation. The foreign ones are the closest to every query.
type autoFx struct {
	*areaFixture
	j        *areaJournal
	label    map[string]string // event id -> j<ordinal>, e1, e2 or f<n>
	lex, vec model.GenerationManifest
}

func newAutoFx(t *testing.T, f *areaFixture, rows []string, foreign int) *autoFx {
	t.Helper()
	j := newAreaJournal(t, f.fx, "main")
	j.text = true
	j.add(rows...)
	j.commit(1, len(rows))
	texts := map[string]string{"e1": "first", "e2": "second"}
	f.imp("a", "ordinary", map[string][]string{"e1": {"first"}, "e2": {"second"}})
	other := map[string][]string{}
	for i := 0; i < foreign; i++ {
		key := fmt.Sprintf("f%02d", i)
		other[key], texts[key] = []string{"foreign"}, "foreign"
	}
	if foreign > 0 {
		f.imp("a", "foreign", other)
	}
	a := &autoFx{areaFixture: f, j: j, label: map[string]string{}}
	var docs []model.IndexDocument
	var ids []string
	var vectors [][]float32
	p, ep := f.proj(), f.emb(false)
	add := func(event, label, text string) {
		a.label[event] = label
		lexical, v := "needle "+label, []float32{0.1, float32(len(docs) + 1), 0}
		if strings.HasPrefix(label, "f") {
			lexical, v = strings.Repeat("needle ", 8)+label, []float32{1, 0.001, 0}
		}
		d := model.IndexDocument{SourceSpans: []model.SpanRef{{EventID: event, Revision: 1, End: len(text)}}, ProjectionProfileID: p.ID,
			LexicalText: lexical, LexicalSHA256: hexSHA(lexical), SourceSHA256: hexSHA(text)}
		d.ID = model.IndexDocumentID(d)
		docs, ids, vectors = append(docs, d), append(ids, d.ID), append(vectors, v)
	}
	for n := range rows {
		add(app.EventID("a", "aluna", "mac", j.key.ExternalID, fmt.Sprintf("e%06d", n+1)), fmt.Sprint("j", n+1), fmt.Sprintf("row e%06d", n+1))
	}
	for key, text := range texts {
		add("a/"+key, key, text)
	}
	a.vec = f.begin("a", model.GenerationVector, p.ID, ep.ID)
	a.lex = f.begin("a", model.GenerationLexical, p.ID, "")
	for _, step := range []error{
		f.s.PutDocuments(f.ctx, owner, "a", a.vec.ID, docs), f.s.PutVectors(f.ctx, owner, "a", a.vec.ID, ids, vectors),
		f.s.PublishGeneration(f.ctx, owner, "a", a.vec.ID, "", seal(int64(len(docs)), int64(len(docs)))),
		f.s.PutDocuments(f.ctx, owner, "a", a.lex.ID, docs), f.s.PublishGeneration(f.ctx, owner, "a", a.lex.ID, "", seal(int64(len(docs)), 0)),
	} {
		if step != nil {
			t.Fatal(step)
		}
	}
	return a
}

func (a *autoFx) labels(page model.QueryPage) string {
	var out []string
	for _, h := range page.Hits {
		out = append(out, a.label[h.Spans[0].EventID])
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// set is what an automatic search for the area can see. Both branches must say the same.
func (a *autoFx) set(area string) string {
	a.t.Helper()
	sel, err := a.s.AutoSelection(a.ctx, owner, "a", area)
	if err != nil {
		a.t.Fatal(err)
	}
	lexical, err := a.s.QueryAutoLexical(a.ctx, owner, "a", a.lex.ID, "needle", 100, sel)
	if err != nil {
		a.t.Fatal(err)
	}
	dense, err := a.s.QueryAutoVectors(a.ctx, owner, "a", a.vec.ID, []float32{1, 0, 0}, 100, sel)
	if err != nil {
		a.t.Fatal(err)
	}
	if l, d := a.labels(lexical), a.labels(dense); l != d {
		a.t.Fatalf("branches disagree: lexical %q, vectors %q", l, d)
	}
	return a.labels(lexical)
}

func (a *autoFx) is(area, want string) {
	a.t.Helper()
	if got := a.set(area); got != want {
		a.t.Fatalf("selection %q, want %q", got, want)
	}
}

func (a *autoFx) mark(area, event, scope string) model.OwnerMark {
	a.t.Helper()
	m, err := a.s.WriteOwnerMark(a.ctx, owner, model.MarkWrite{SpaceID: "a", Action: "attach", ContextID: area, Scope: scope, SessionID: "s",
		Evidence: &model.SourceRef{EventID: event, Revision: 1}})
	if err != nil {
		a.t.Fatal(err)
	}
	return m
}

func (a *autoFx) event(n int) string {
	return app.EventID("a", "aluna", "mac", a.j.key.ExternalID, fmt.Sprintf("e%06d", n))
}

var twoAreaRows = func(a, b string) []string {
	return []string{ctxStart(a), in("t1"), out("t1"), end("t1"), ctxStart(b), in("t2"), out("t2"), end("t2")}
}

// More than k stronger foreign fragments never push out an own one, in either branch; an area with
// nothing in it gives nothing; an unknown area is an error.
func TestAutoSelectionBothBranchesBeforeTopK(t *testing.T) {
	f := areas(t)
	a, b, empty := f.area("A"), f.area("B"), f.area("Empty")
	x := newAutoFx(t, f, twoAreaRows(a, b), 30)
	x.j.want(names(a, "A", b, "B"), "2-3:A 6-7:B")
	for _, k := range []int{2, 30} {
		global, err := x.s.QueryLexical(x.ctx, owner, "a", x.lex.ID, "needle", k)
		dense, err2 := x.s.QueryVectors(x.ctx, owner, "a", x.vec.ID, []float32{1, 0, 0}, k)
		if err != nil || err2 != nil || len(global.Hits) != k || len(dense.Hits) != k ||
			strings.Contains(x.labels(global), "j") || strings.Contains(x.labels(dense), "j") {
			t.Fatalf("fixture: foreign fragments must fill the global top %d: %q %q %v %v", k, x.labels(global), x.labels(dense), err, err2)
		}
	}
	sel, err := x.s.AutoSelection(x.ctx, owner, "a", a)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []int{2, 100} {
		lexical, err := x.s.QueryAutoLexical(x.ctx, owner, "a", x.lex.ID, "needle", k, sel)
		dense, err2 := x.s.QueryAutoVectors(x.ctx, owner, "a", x.vec.ID, []float32{1, 0, 0}, k, sel)
		if err != nil || err2 != nil || x.labels(lexical) != "j2 j3" || x.labels(dense) != "j2 j3" || lexical.Exhausted != (k == 100) || dense.Exhausted != (k == 100) {
			t.Fatalf("k=%d: %+v %+v %v %v", k, lexical, dense, err, err2)
		}
	}
	x.is(empty, "")
	if sel, err := x.s.AutoSelection(x.ctx, owner, "a", empty); err != nil || sel == nil || len(sel.Segments)+len(sel.Conversations)+len(sel.Points) != 0 {
		t.Fatal("an empty selection must be a selection", sel, err)
	}
	if _, err := x.s.AutoSelection(x.ctx, owner, "a", "no-such-area"); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("unknown area", err)
	}
	if _, err := x.s.QueryAutoLexical(x.ctx, owner, "a", x.lex.ID, "needle", 2, nil); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("no selection must not mean no restriction", err)
	}
}

// A point decision beats the conversation and the journal segment in both directions until it is
// removed; a mark on a whole Aluna conversation never moves a journal row.
func TestAutoSelectionPointDecisionPriority(t *testing.T) {
	f := areas(t)
	a, b := f.area("A"), f.area("B")
	x := newAutoFx(t, f, twoAreaRows(a, b), 0)
	x.is(a, "j2 j3")
	x.is(b, "j6 j7")
	x.mark(a, "a/e1", "conversation")
	x.is(a, "e1 e2 j2 j3")
	before, _ := x.s.AutoSelection(x.ctx, owner, "a", a)
	x.mark(a, x.event(7), "conversation") // j7 was said in B
	if after, _ := x.s.AutoSelection(x.ctx, owner, "a", a); after.Fingerprint != before.Fingerprint {
		t.Fatal("a conversation mark changed an Aluna journal")
	}
	x.is(b, "j6 j7")
	x.mark(b, x.event(2), "point")
	x.is(a, "e1 e2 j3")
	x.is(b, "j2 j6 j7")
	away := x.mark(b, "a/e1", "point")
	x.is(a, "e2 j3")
	x.is(b, "e1 j2 j6 j7")
	if _, err := x.s.WriteOwnerMark(x.ctx, owner, model.MarkWrite{SpaceID: "a", Action: "remove", MarkID: away.ID, ExpectedRevision: away.Revision, SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	x.is(a, "e1 e2 j3")
	x.is(b, "j2 j6 j7")
	x.mark(a, x.event(3), "point")
	x.mark(b, x.event(3), "point") // one row in two areas fits neither of them
	x.is(a, "e1 e2")
}

// Parents, links and merges are read at each selection; no document is rebuilt.
func TestAutoSelectionFollowsAreaGraph(t *testing.T) {
	f := areas(t)
	a, b := f.area("A"), f.area("B")
	c := f.area("C", a)
	rows := append(twoAreaRows(a, b), ctxStart(c), in("t3"), out("t3"), end("t3"))
	x := newAutoFx(t, f, rows, 0)
	x.is(a, "j2 j3")
	x.is(c, "j10 j11 j2 j3") // a child sees its parents, a parent not its children
	x.mark(a, x.event(3), "point")
	x.mark(c, x.event(3), "point") // A and C together fit C, not A
	x.is(a, "j2")
	x.is(c, "j10 j11 j2 j3")
	f.edit(f.request("link", c, "", b))
	x.is(c, "j10 j11 j2 j3 j6 j7")
	f.edit(f.request("unlink", c, "", a))
	x.is(c, "j10 j11 j6 j7")
	merge := f.request("merge", b, "", "")
	merge.TargetID = a
	f.edit(merge)
	x.is(a, "j2 j6 j7")
	x.is(b, "j2 j6 j7") // the merged area is its survivor
	x.is(c, "j10 j11 j2 j3 j6 j7")
}
