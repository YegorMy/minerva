package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func setEvent(t *testing.T, f *fx, event, role, at string) {
	t.Helper()
	if _, err := f.s.db.Exec(`UPDATE event_revisions SET body=json_set(CAST(body AS TEXT),'$.role',?,'$.occurred_at',?) WHERE event_id=?`, role, at, event); err != nil {
		t.Fatal(err)
	}
}

func inferred(req string, premises ...model.MemoryRef) model.BeliefWrite {
	w := bw("", 0, req, model.StatusActive)
	w.Basis = model.BasisInferred
	w.Premises = premises
	return w
}

func open(t *testing.T, f *fx, ref model.MemoryRef) model.MemoryView {
	t.Helper()
	v, err := f.s.OpenMemory(f.ctx, owner, ref)
	if err != nil {
		t.Fatalf("open %v: %v", ref, err)
	}
	return v
}

func TestEvidenceWhereFromQuoteAndActor(t *testing.T) {
	f := bfx(t)
	f.imp("a", "art3", map[string][]string{"e3": {"assistant suggests tea"}})
	setEvent(t, f, "a/e1", "user", "2026-03-04T05:06:07Z")
	setEvent(t, f, "a/e3", "assistant", "2026-03-05T05:06:07Z")
	r := mustRemember(t, f, bw("", 0, "q1", model.StatusActive, span("a/e1", 2, 6)))
	res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: r.Ref})
	if err != nil || len(res.Items) != 1 || res.Truncated {
		t.Fatalf("%+v %v", res, err)
	}
	it := res.Items[0]
	want := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if it.Quote != textE1[2:6] || it.Actor != "user" || it.OccurredAt == nil || !it.OccurredAt.Equal(want) ||
		it.ConversationID != "conv-a" || it.ContextID != app.ConversationContextID("conv-a") || it.Provider != "fix" ||
		it.Role != "direct" || it.Depth != 0 || it.Via != r.Ref || it.Span == nil || it.Unavailable != "" {
		t.Fatalf("item %+v", it)
	}
	ra := mustRemember(t, f, bw("", 0, "q2", model.StatusActive, span("a/e3", 0, 9)))
	res, err = f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ra.Ref})
	if err != nil || len(res.Items) != 1 || res.Items[0].Actor != "assistant" || res.Items[0].Quote != "assistant" {
		t.Fatalf("%+v %v", res, err)
	}
	f.reopen()
	res2, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ra.Ref})
	if err != nil || js(res2) != js(res) {
		t.Fatalf("after reopen %+v %v", res2, err)
	}
}

func TestOpenStaleNotHeadCorrectedAndPremiseStale(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "A", model.StatusActive, span("a/e1", 0, 10)))
	d := mustRemember(t, f, inferred("D", a.Ref))
	if v := open(t, f, a.Ref); v.Freshness != model.FreshnessCurrent || v.Head != 1 || len(v.Reasons) != 0 || v.Belief == nil || !v.CanDrillDown {
		t.Fatalf("head %+v", v)
	}
	if v := open(t, f, d.Ref); v.Freshness != model.FreshnessCurrent || v.Belief == nil {
		t.Fatalf("dependent %+v", v)
	}
	cr, err := f.s.Revise(f.ctx, owner, narrowRequest(a.Ref, "rev1", span("a/e1", 0, 10)))
	if err != nil {
		t.Fatal(err)
	}
	old := open(t, f, a.Ref)
	if old.Freshness != model.FreshnessStale || old.Head != 2 || strings.Join(old.Reasons, ",") != "not_head,corrected" ||
		old.Belief == nil || old.Belief.Revision != 1 || len(old.Corrections) != 1 || old.Corrections[0] != cr.Correction {
		t.Fatalf("old %+v", old)
	}
	// An active status of an old revision is not freshness; the head is current.
	head := open(t, f, model.MemoryRef{Kind: model.RefBelief, ID: a.Ref.ID, Revision: 2})
	if head.Freshness != model.FreshnessCurrent || head.Belief.Status != model.StatusActive || len(head.Corrections) != 1 {
		t.Fatalf("head %+v", head)
	}
	dv := open(t, f, d.Ref)
	if dv.Freshness != model.FreshnessStale || strings.Join(dv.Reasons, ",") != "premise_stale" || dv.Belief == nil {
		t.Fatalf("dependent after correction %+v", dv)
	}
	// The correction opens as an immutable current object.
	cv := open(t, f, cr.Correction)
	if cv.Correction == nil || cv.Correction.Rejected != "dark theme everywhere" || cv.Freshness != model.FreshnessCurrent || cv.Belief != nil {
		t.Fatalf("correction %+v", cv)
	}
	// A nonexistent revision is not found for the owner and denied to others.
	_, err = f.s.OpenMemory(f.ctx, owner, model.MemoryRef{Kind: model.RefBelief, ID: a.Ref.ID, Revision: 9})
	is(t, err, model.ErrNotFound, "missing revision")
	_, err = f.s.OpenMemory(f.ctx, model.Auth{Principal: "x", Spaces: []string{"a"}}, model.MemoryRef{Kind: model.RefBelief, ID: "nope", Revision: 1})
	is(t, err, model.ErrDenied, "unknown id non-owner")
}

func TestPremiseChainBeyondBudgetIsUnverified(t *testing.T) {
	f := bfx(t)
	prev := mustRemember(t, f, bw("", 0, "c0", model.StatusActive, span("a/e1", 0, 10))).Ref
	chain := []model.MemoryRef{prev}
	for i := 1; i < 6; i++ {
		prev = mustRemember(t, f, inferred(fmt.Sprintf("c%d", i), prev)).Ref
		chain = append(chain, prev)
	}
	if err := f.s.SetFreshnessBudget(model.FreshnessBudget{MaxNodes: 3}); err != nil {
		t.Fatal(err)
	}
	top := chain[5]
	v := open(t, f, top)
	if v.Freshness != model.FreshnessUnverified || len(v.Reasons) != 1 || v.Reasons[0] != model.ReasonTraversalLimit || v.Belief != nil {
		t.Fatalf("top %+v", v)
	}
	if v := open(t, f, chain[2]); v.Freshness != model.FreshnessCurrent {
		t.Fatalf("boundary %+v", v)
	}
	chk, err := f.s.FilterCurrentMemory(f.ctx, owner, "a", []model.MemoryRef{top, chain[2]})
	if err != nil || chk[0].Freshness != model.FreshnessUnverified || chk[0].Reason != model.ReasonTraversalLimit || chk[1].Freshness != model.FreshnessCurrent {
		t.Fatalf("%+v %v", chk, err)
	}
	if err := f.s.SetFreshnessBudget(model.FreshnessBudget{MaxNodes: -1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("invalid budget accepted: %v", err)
	}
	if err := f.s.SetFreshnessBudget(model.FreshnessBudget{}); err != nil {
		t.Fatal(err)
	}
	if v := open(t, f, top); v.Freshness != model.FreshnessCurrent || v.Belief == nil {
		t.Fatalf("default budget %+v", v)
	}
}

// outcome reduces an Open result and a Filter result to one comparable shape.
type outcome struct {
	kind   string // freshness, "denied" or "notfound"
	reason string
	head   int64
	text   bool
}

func openOutcome(f *fx, auth model.Auth, ref model.MemoryRef) (outcome, error) {
	v, err := f.s.OpenMemory(f.ctx, auth, ref)
	switch {
	case errors.Is(err, model.ErrDenied):
		return outcome{kind: "denied"}, nil
	case errors.Is(err, model.ErrNotFound):
		return outcome{kind: "notfound"}, nil
	case err != nil:
		return outcome{}, err
	}
	o := outcome{kind: string(v.Freshness), head: v.Head, text: v.Belief != nil || v.Correction != nil}
	if v.Freshness != model.FreshnessCurrent && len(v.Reasons) > 0 {
		o.reason = v.Reasons[0]
	}
	return o, nil
}

func filterOutcome(f *fx, auth model.Auth, ref model.MemoryRef) (outcome, error) {
	c, err := f.s.FilterCurrentMemory(f.ctx, auth, "a", []model.MemoryRef{ref})
	if err != nil {
		return outcome{}, err
	}
	if len(c) != 1 || c[0].Ref != ref {
		return outcome{}, fmt.Errorf("filter shape %+v", c)
	}
	if c[0].Reason == model.ReasonDenied {
		return outcome{kind: "denied"}, nil
	}
	return outcome{kind: string(c[0].Freshness), reason: c[0].Reason, head: c[0].Head}, nil
}

// agree asserts Open and Filter give the same verdict for ref and returns it.
func agree(t *testing.T, f *fx, auth model.Auth, ref model.MemoryRef) outcome {
	t.Helper()
	o, err := openOutcome(f, auth, ref)
	if err != nil {
		t.Fatal(err)
	}
	fl, err := filterOutcome(f, auth, ref)
	if err != nil {
		t.Fatal(err)
	}
	if o.kind == "notfound" {
		o.kind = "denied" // Filter never distinguishes an unknown ref from a denied one
	}
	o.text = false
	if o != fl {
		t.Fatalf("%v: open %+v vs filter %+v", ref, o, fl)
	}
	return o
}

func TestReadPathTransitiveProtectionTable(t *testing.T) {
	f := bfx(t)
	a, b, corr := chainEAB(t, f)
	a1 := a // revision 1 of A is corrected and no longer the head
	deny := false
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("no")
		}
		return nil
	})
	missing := model.MemoryRef{Kind: model.RefBelief, ID: "nope", Revision: 1}
	foreign := model.Auth{Principal: "far", Spaces: []string{"zzz"}}
	type want struct{ kind, reason string }
	check := func(label string, w map[model.MemoryRef]want) {
		t.Helper()
		for ref, exp := range w {
			o := agree(t, f, owner, ref)
			if o.kind != exp.kind || o.reason != exp.reason {
				t.Fatalf("%s %v: got %+v want %+v", label, ref, o, exp)
			}
		}
		// Another space never learns anything.
		for _, ref := range []model.MemoryRef{a, b, corr} {
			if _, err := f.s.OpenMemory(f.ctx, foreign, ref); !errors.Is(err, model.ErrDenied) {
				t.Fatalf("%s foreign %v", label, err)
			}
		}
	}
	for round := 0; round < 2; round++ {
		f.reopenGate(gate)
		deny = false
		// B rests on A@1, which a correction turned stale: text is served as stale.
		check("allowed", map[model.MemoryRef]want{
			a1:      {"stale", "not_head"},
			b:       {"stale", "premise_stale"},
			corr:    {"current", ""},
			missing: {"denied", ""},
		})
		if v := open(t, f, b); v.Belief == nil || v.Belief.Statement != "secret statement of B" {
			t.Fatalf("allowed text %+v", v)
		}
		deny = true
		check("gate denial", map[model.MemoryRef]want{
			a1: {"denied", ""}, b: {"denied", ""}, corr: {"denied", ""},
		})
		for _, ref := range []model.MemoryRef{a1, b, corr} {
			v, err := f.s.OpenMemory(f.ctx, owner, ref)
			is(t, err, model.ErrDenied, "open under denial")
			if v.Belief != nil || v.Correction != nil {
				t.Fatal("text with denial")
			}
		}
		for _, id := range []string{a.ID, b.ID} {
			h, err := f.s.BeliefHistory(f.ctx, owner, id)
			is(t, err, model.ErrDenied, "history under denial")
			if len(h) != 0 {
				t.Fatal("history text with denial")
			}
		}
		res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: b})
		is(t, err, model.ErrDenied, "evidence under denial")
		if len(res.Items) != 0 {
			t.Fatal("evidence items with denial")
		}
	}
	// Deletion: everything derived from E becomes unavailable, nothing is denied.
	f.reopenGate(gate)
	deny = false
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		check("deleted", map[model.MemoryRef]want{
			a1: {"unavailable", "quarantined"}, b: {"unavailable", "quarantined"}, corr: {"unavailable", "quarantined"},
		})
		for _, ref := range []model.MemoryRef{a1, b, corr} {
			v := open(t, f, ref)
			if v.Belief != nil || v.Correction != nil || v.Freshness != model.FreshnessUnavailable || len(v.Reasons) == 0 {
				t.Fatalf("unavailable view %+v", v)
			}
		}
		for _, id := range []string{a.ID, b.ID} {
			h, err := f.s.BeliefHistory(f.ctx, owner, id)
			is(t, err, model.ErrDeleted, "history after delete")
			if len(h) != 0 {
				t.Fatal("history text after delete")
			}
		}
		res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: b})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Items) == 0 {
			t.Fatal("expected unavailable markers")
		}
		for _, it := range res.Items {
			if it.Role == "direct" && (it.Unavailable != "deleted" || it.Quote != "" || it.Actor != "") {
				t.Fatalf("substitute text for a deleted root: %+v", it)
			}
		}
		f.reopenGate(gate)
	}
}

func TestOpenRootClosureBoundIsUnverifiedNotCurrent(t *testing.T) {
	f := bfx(t)
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	n := closureMaxBeliefs + 5
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%05d", i)
		tx.Exec("INSERT INTO beliefs(id,space_id,current_revision) VALUES(?,?,1)", id, "a")
		tx.Exec(`INSERT INTO belief_revisions(belief_id,revision,body,status,basis,record_kind,attribution,author,recorded_at) VALUES(?,1,'{}','active','inferred','fact','unknown','x','2026-01-01T00:00:00Z')`, id)
		if i > 0 {
			tx.Exec("INSERT INTO belief_premises(belief_id,revision,ord,premise_kind,premise_id,premise_revision) VALUES(?,1,0,'belief',?,1)", id, fmt.Sprintf("c%05d", i-1))
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	top := model.MemoryRef{Kind: model.RefBelief, ID: fmt.Sprintf("c%05d", n-1), Revision: 1}
	o := agree(t, f, owner, top)
	if o.kind != "unverified" || o.reason != model.ReasonTraversalLimit {
		t.Fatalf("%+v", o)
	}
	_, err = f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: top})
	is(t, err, model.ErrDenied, "evidence over closure bound")
}

func manyEvidence(t *testing.T, f *fx) model.MemoryRef {
	t.Helper()
	w := bw("", 0, "many", model.StatusActive, span("a/e1", 0, 4), span("a/e1", 4, 8), span("a/e1", 8, 12), span("a/e1", 12, 16), span("a/e2", 0, 5))
	return mustRemember(t, f, w).Ref
}

func pageAll(t *testing.T, f *fx, auth model.Auth, req model.EvidenceRequest) ([]model.EvidenceItem, int) {
	t.Helper()
	var items []model.EvidenceItem
	pages := 0
	for {
		res, err := f.s.Evidence(f.ctx, auth, req)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		items = append(items, res.Items...)
		if res.Cursor == "" {
			if res.Truncated && res.NoContinuation == "" {
				t.Fatal("truncated without cursor needs no_continuation")
			}
			return items, pages
		}
		req.Cursor = res.Cursor
		if pages > 50 {
			t.Fatal("cursor loop")
		}
	}
}

func TestEvidencePaginationDeterministic(t *testing.T) {
	f := bfx(t)
	ref := manyEvidence(t, f)
	full, pages := pageAll(t, f, owner, model.EvidenceRequest{Ref: ref})
	if pages != 1 || len(full) != 5 || full[0].Quote != textE1[0:4] || full[4].Quote != "unrel" {
		t.Fatalf("%d %+v", pages, full)
	}
	for run := 0; run < 2; run++ {
		got, pages := pageAll(t, f, owner, model.EvidenceRequest{Ref: ref, MaxItems: 2})
		if pages != 3 || js(got) != js(full) {
			t.Fatalf("items paging: %d pages, %v", pages, got)
		}
		f.reopen()
	}
	// MaxBytes cuts pages too (4-5 byte quotes).
	got, pages := pageAll(t, f, owner, model.EvidenceRequest{Ref: ref, MaxBytes: 8})
	if pages < 3 || js(got) != js(full) {
		t.Fatalf("bytes paging: %d pages", pages)
	}
	res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref, MaxItems: 2})
	if err != nil || !res.Truncated || res.TruncationReason != model.TruncatedItems || res.Cursor == "" || res.NoContinuation != "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestEvidenceDeletionBetweenPages(t *testing.T) {
	f := bfx(t)
	ref := manyEvidence(t, f)
	p1, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref, MaxItems: 4})
	if err != nil || len(p1.Items) != 4 || p1.Cursor == "" || p1.Items[3].Unavailable != "" {
		t.Fatalf("%+v %v", p1, err)
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art2"); err != nil {
		t.Fatal(err)
	}
	p2, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref, MaxItems: 4, Cursor: p1.Cursor})
	if err != nil || len(p2.Items) != 1 {
		t.Fatalf("%+v %v", p2, err)
	}
	if it := p2.Items[0]; it.Unavailable != "deleted" || it.Quote != "" || it.Actor != "" {
		t.Fatalf("deleted root on page 2: %+v", it)
	}
}

func TestEvidenceCursorBinding(t *testing.T) {
	f := bfx(t)
	ref := manyEvidence(t, f)
	other := mustRemember(t, f, bw("", 0, "oth", model.StatusActive, span("a/e1", 0, 3), span("a/e1", 3, 6))).Ref
	res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref, MaxItems: 2, MaxDepth: 4})
	if err != nil || res.Cursor == "" {
		t.Fatalf("%+v %v", res, err)
	}
	ok := model.EvidenceRequest{Ref: ref, MaxItems: 2, MaxDepth: 4, Cursor: res.Cursor}
	if _, err := f.s.Evidence(f.ctx, owner, ok); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.MaxDepth = 5
	_, err = f.s.Evidence(f.ctx, owner, bad)
	is(t, err, model.ErrInvalid, "different max depth")
	bad = ok
	bad.Ref = other
	_, err = f.s.Evidence(f.ctx, owner, bad)
	is(t, err, model.ErrInvalid, "different ref")
	p2 := model.Auth{Principal: "p2", Spaces: []string{"a"}}
	_, err = f.s.Evidence(f.ctx, p2, ok)
	is(t, err, model.ErrInvalid, "different principal")
	for _, c := range []string{"@@@", "e30", "bm90LWpzb24"} {
		bad = ok
		bad.Cursor = c
		_, err = f.s.Evidence(f.ctx, owner, bad)
		is(t, err, model.ErrInvalid, "garbage cursor "+c)
	}
	// MaxItems/MaxBytes may change between pages.
	ok.MaxItems = 1
	if _, err := f.s.Evidence(f.ctx, owner, ok); err != nil {
		t.Fatal(err)
	}
}

func TestEvidenceOversizedQuoteNoContinuation(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"short one", strings.Repeat("x", 100)}})
	ref := mustRemember(t, f, bw("", 0, "big", model.StatusActive,
		model.EvidenceRef{Span: &model.SpanRef{EventID: "a/e1", Revision: 1, PartIndex: 0, Start: 0, End: 5}},
		model.EvidenceRef{Span: &model.SpanRef{EventID: "a/e1", Revision: 1, PartIndex: 1, Start: 0, End: 100}})).Ref
	res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref, MaxBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.TruncationReason != model.TruncatedOversizedQuote || res.Cursor != "" || res.NoContinuation == "" ||
		len(res.Items) != 1 || res.Items[0].Quote != "short" {
		t.Fatalf("%+v", res)
	}
	for _, it := range res.Items {
		if len(it.Quote) > 10 {
			t.Fatal("quote truncated into the page")
		}
	}
	// Raising the budget returns the whole quote untruncated.
	res, err = f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref, MaxBytes: 200})
	if err != nil || res.Truncated || len(res.Items) != 2 || len(res.Items[1].Quote) != 100 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestEvidenceEventLevelHasNoQuote(t *testing.T) {
	f := bfx(t)
	setEvent(t, f, "a/e2", "tool", "2026-01-02T03:04:05Z")
	ref := mustRemember(t, f, bw("", 0, "evt", model.StatusActive, ev("a/e2"))).Ref
	res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref})
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	it := res.Items[0]
	if it.Quote != "" || it.Span != nil || it.Event == nil || it.Event.EventID != "a/e2" || it.Actor != "tool" || it.OccurredAt == nil {
		t.Fatalf("%+v", it)
	}
}

func TestEvidenceBFSDiamondOrderAndDepth(t *testing.T) {
	f := bfx(t)
	d := mustRemember(t, f, bw("", 0, "D", model.StatusActive, span("a/e1", 0, 6))).Ref
	b := mustRemember(t, f, inferred("B", d)).Ref
	c := mustRemember(t, f, inferred("C", d)).Ref
	top := inferred("A", b, c)
	top.Evidence = []model.EvidenceRef{span("a/e2", 0, 3)}
	a := mustRemember(t, f, top).Ref
	res, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: a})
	if err != nil || res.Truncated {
		t.Fatalf("%+v %v", res, err)
	}
	var got []string
	seen := map[string]bool{}
	for _, it := range res.Items {
		key := fmt.Sprintf("%s/%d/%v/%v/%s", it.Role, it.Depth, it.Via, it.Premise, it.Quote)
		if seen[key] {
			t.Fatalf("duplicate item %s", key)
		}
		seen[key] = true
		if it.Role == "premise" {
			got = append(got, "P:"+it.Premise.ID[len(it.Premise.ID)-3:]+fmt.Sprint(it.Depth))
		} else {
			got = append(got, "E:"+it.Quote)
		}
	}
	prem := 0
	for _, it := range res.Items {
		if it.Role == "premise" && it.Premise.ID == d.ID {
			prem++
		}
	}
	if prem != 1 || len(res.Items) != 1+3+1 {
		t.Fatalf("diamond: %d premise items of D, %d items: %v", prem, len(res.Items), got)
	}
	if res.Items[0].Role != "direct" || res.Items[0].Quote != "unr" || res.Items[1].Premise.ID != b.ID || res.Items[2].Premise.ID != c.ID ||
		res.Items[3].Premise.ID != d.ID || res.Items[3].Depth != 2 || res.Items[4].Quote != textE1[:6] || res.Items[4].Via != d {
		t.Fatalf("order %+v", res.Items)
	}
	// MaxDepth 1 stops at B and C and says so, without a cursor.
	res, err = f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: a, MaxDepth: 1})
	if err != nil || !res.Truncated || res.TruncationReason != model.TruncatedDepth || res.Cursor != "" || res.NoContinuation == "" || len(res.Items) != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestEvidenceRecordsPolicyOperations(t *testing.T) {
	f := bfx(t)
	var ops []string
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		ops = append(ops, fmt.Sprintf("%s:%s", r.Operation, r.ObjectID))
		return nil
	}))
	ref := mustRemember(t, f, bw("", 0, "p", model.StatusActive, span("a/e1", 0, 3))).Ref
	ops = nil
	if _, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(ops, " ")
	if !strings.Contains(all, "memory.history:"+ref.ID) || !strings.Contains(all, "source.read:a/e1") {
		t.Fatalf("ops %s", all)
	}
}

func TestBeliefHistoryAllRevisions(t *testing.T) {
	f := bfx(t)
	r1 := mustRemember(t, f, bw("", 0, "h1", model.StatusActive, span("a/e1", 0, 10)))
	mustRemember(t, f, bw(r1.Ref.ID, 1, "h2", model.StatusActive, span("a/e1", 0, 10)))
	h, err := f.s.BeliefHistory(f.ctx, owner, r1.Ref.ID)
	if err != nil || len(h) != 2 || h[0].Revision != 1 || h[1].Revision != 2 || h[1].Statement != "stmt h2" {
		t.Fatalf("%+v %v", h, err)
	}
	_, err = f.s.BeliefHistory(f.ctx, owner, "nope")
	is(t, err, model.ErrNotFound, "unknown")
	_, err = f.s.BeliefHistory(f.ctx, model.Auth{Principal: "x", Spaces: []string{"a"}}, "nope")
	is(t, err, model.ErrDenied, "unknown non-owner")
}

// ---- ScanBeliefs / MemoryWatermarks ----

func scanAll(t *testing.T, f *fx, auth model.Auth, space string, lim model.ScanLimits) (items []model.BeliefBatchItem, skipped, batches, ineligible int) {
	t.Helper()
	cur := model.BeliefCursor{}
	for {
		b, err := f.s.ScanBeliefs(f.ctx, auth, space, cur, lim)
		if err != nil {
			t.Fatal(err)
		}
		batches++
		items = append(items, b.Items...)
		skipped += b.Skipped
		ineligible += b.Ineligible
		for _, it := range b.Items {
			if err := it.Validate(); err != nil {
				t.Fatal(err)
			}
		}
		mem, ctl, err := f.s.MemoryWatermarks(f.ctx, auth, space)
		if err != nil || mem != b.MemoryWatermark || ctl != b.ControlWatermark {
			t.Fatalf("watermarks batch (%d,%d) vs (%d,%d) %v", b.MemoryWatermark, b.ControlWatermark, mem, ctl, err)
		}
		if b.Next == nil {
			return
		}
		if b.Next.AfterBeliefID <= cur.AfterBeliefID {
			t.Fatal("cursor did not advance")
		}
		cur = *b.Next
		if batches > 100 {
			t.Fatal("scan loop")
		}
	}
}

func TestScanBeliefsKeysetOversizedQuarantinedAndStatuses(t *testing.T) {
	f := bfx(t)
	statuses := []string{model.StatusActive, model.StatusCandidate, model.StatusRetracted, model.StatusSuperseded, model.StatusDisputed, model.StatusArchived}
	want := map[string]string{}
	for i, st := range statuses {
		r := mustRemember(t, f, bw("", 0, fmt.Sprintf("s%d", i), st, span("a/e1", 0, 10)))
		want[r.Ref.ID] = st
	}
	big := bw("", 0, "big", model.StatusActive, span("a/e1", 0, 10))
	big.Statement = strings.Repeat("g", 3000)
	bigRef := mustRemember(t, f, big).Ref
	want[bigRef.ID] = model.StatusActive
	// Two beliefs on e2 will be quarantined by deleting art2.
	q1 := mustRemember(t, f, bw("", 0, "q1", model.StatusActive, span("a/e2", 0, 5))).Ref
	q2 := mustRemember(t, f, bw("", 0, "q2", model.StatusActive, ev("a/e2"))).Ref
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art2"); err != nil {
		t.Fatal(err)
	}
	total := len(want) + 2
	for _, lim := range []model.ScanLimits{{MaxItems: 1, MaxBytes: 1 << 20}, {MaxItems: 3, MaxBytes: 1 << 20}, {MaxItems: 100, MaxBytes: 1200}, {MaxItems: 2, MaxBytes: 700}} {
		items, skipped, batches, ineligible := scanAll(t, f, owner, "a", lim)
		seen := map[string]bool{}
		oversized := 0
		for _, it := range items {
			if seen[it.Ref.ID] {
				t.Fatalf("%+v: %s twice", lim, it.Ref.ID)
			}
			seen[it.Ref.ID] = true
			if it.Ref.ID == q1.ID || it.Ref.ID == q2.ID {
				t.Fatalf("%+v: quarantined belief scanned", lim)
			}
			if it.Oversized {
				oversized++
				if it.Belief != nil || it.Ref.ID != bigRef.ID {
					t.Fatalf("oversized marker %+v", it)
				}
				continue
			}
			if it.Belief == nil || it.Belief.Status != want[it.Ref.ID] {
				t.Fatalf("%+v: item %+v", lim, it)
			}
		}
		if len(items)+skipped+ineligible != total || ineligible != 2 || skipped != 0 || len(items) != len(want) {
			t.Fatalf("%+v: items %d ineligible %d skipped %d want %d examined", lim, len(items), ineligible, skipped, total)
		}
		if lim.MaxBytes < 3000 && oversized != 1 {
			t.Fatalf("%+v: oversized %d", lim, oversized)
		}
		if lim.MaxBytes >= 1<<20 && oversized != 0 {
			t.Fatalf("%+v: unexpected oversized", lim)
		}
		if lim.MaxItems == 1 && batches != total {
			t.Fatalf("batches %d", batches)
		}
	}
	// A bad limit and a stranger are refused.
	_, err := f.s.ScanBeliefs(f.ctx, owner, "a", model.BeliefCursor{}, model.ScanLimits{})
	is(t, err, model.ErrInvalid, "zero limits")
	_, err = f.s.ScanBeliefs(f.ctx, model.Auth{Principal: "x", Spaces: []string{"zzz"}}, "a", model.BeliefCursor{}, model.ScanLimits{MaxItems: 1, MaxBytes: 1})
	is(t, err, model.ErrDenied, "stranger")
}

func TestScanBeliefsSkipsProtectedAndEmptySpace(t *testing.T) {
	f := bfx(t)
	mustRemember(t, f, bw("", 0, "p1", model.StatusActive, span("a/e1", 0, 4)))
	mustRemember(t, f, bw("", 0, "p2", model.StatusActive, span("a/e2", 0, 4)))
	deny := true
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("no")
		}
		return nil
	}))
	items, skipped, _, _ := scanAll(t, f, owner, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
	if len(items) != 1 || skipped != 1 || items[0].Belief.Statement != "stmt p2" {
		t.Fatalf("%d items, %d skipped", len(items), skipped)
	}
	deny = false
	items, skipped, _, _ = scanAll(t, f, owner, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
	if len(items) != 2 || skipped != 0 {
		t.Fatalf("%d items, %d skipped", len(items), skipped)
	}
	// An empty space gives an empty batch that still carries the watermarks.
	b, err := f.s.ScanBeliefs(f.ctx, owner, "empty", model.BeliefCursor{}, model.ScanLimits{MaxItems: 5, MaxBytes: 100})
	mem, ctl, werr := f.s.MemoryWatermarks(f.ctx, owner, "empty")
	if err != nil || werr != nil || len(b.Items) != 0 || b.Items == nil || b.Next != nil || b.Skipped != 0 || b.MemoryWatermark != mem || b.ControlWatermark != ctl || mem == 0 {
		t.Fatalf("empty batch %+v %v %v (%d,%d)", b, err, werr, mem, ctl)
	}
	raw, _ := json.Marshal(b)
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("%s", raw)
	}
}

func TestScanWatermarksMoveWithMemoryChanges(t *testing.T) {
	f := bfx(t)
	m0, c0, err := f.s.MemoryWatermarks(f.ctx, owner, "a")
	if err != nil {
		t.Fatal(err)
	}
	a := mustRemember(t, f, bw("", 0, "w1", model.StatusActive, span("a/e1", 0, 10)))
	m1, c1, _ := f.s.MemoryWatermarks(f.ctx, owner, "a")
	if m1 != m0+1 || c1 != c0 {
		t.Fatalf("remember (%d,%d)->(%d,%d)", m0, c0, m1, c1)
	}
	if _, err := f.s.Remember(f.ctx, owner, bw("", 0, "w1", model.StatusActive, span("a/e1", 0, 10))); err != nil {
		t.Fatal(err)
	}
	if m, c, _ := f.s.MemoryWatermarks(f.ctx, owner, "a"); m != m1 || c != c1 {
		t.Fatal("replay moved watermarks")
	}
	if _, err := f.s.Revise(f.ctx, owner, narrowRequest(a.Ref, "wr", span("a/e1", 0, 10))); err != nil {
		t.Fatal(err)
	}
	if m, c, _ := f.s.MemoryWatermarks(f.ctx, owner, "a"); m != m1+1 || c != c1+1 {
		t.Fatalf("correction (%d,%d) from (%d,%d)", m, c, m1, c1)
	}
	// The scan sees the new head only.
	items, _, _, _ := scanAll(t, f, owner, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
	if len(items) != 1 || items[0].Ref.Revision != 2 {
		t.Fatalf("%+v", items)
	}
}

func TestFilterCurrentMemoryOrderShapeAndSpace(t *testing.T) {
	f := bfx(t)
	f.imp("b", "artb", map[string][]string{"e9": {"other space text"}})
	a := mustRemember(t, f, bw("", 0, "a", model.StatusCandidate, span("a/e1", 0, 10)))
	wb := bw("", 0, "b", model.StatusActive, span("b/e9", 0, 5))
	wb.SpaceID = "b"
	b := mustRemember(t, f, wb)
	refs := []model.MemoryRef{b.Ref, a.Ref, {Kind: model.RefBelief, ID: a.Ref.ID, Revision: 7}}
	got, err := f.s.FilterCurrentMemory(f.ctx, owner, "a", refs)
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	for i := range refs {
		if got[i].Ref != refs[i] {
			t.Fatalf("ref %d mismatch", i)
		}
	}
	// A ref of another space is denied, a candidate head is still a current head.
	if got[0].Freshness != model.FreshnessUnavailable || got[0].Reason != model.ReasonDenied ||
		got[1].Freshness != model.FreshnessCurrent || got[1].Head != 1 || got[2].Reason != model.ReasonDenied {
		t.Fatalf("%+v", got)
	}
	// The whole call is refused for a caller who may not read the space.
	_, err = f.s.FilterCurrentMemory(f.ctx, model.Auth{Principal: "z", Spaces: []string{"b"}}, "a", refs)
	is(t, err, model.ErrDenied, "space denied")
	_, err = f.s.FilterCurrentMemory(f.ctx, owner, "a", []model.MemoryRef{{Kind: "x", ID: "y", Revision: 1}})
	is(t, err, model.ErrInvalid, "bad ref")
}
