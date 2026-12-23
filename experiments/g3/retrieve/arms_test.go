package retrieve_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
)

var (
	rawKey     = store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
	memKey     = store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtTerra}
	hybridKey  = store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}
	qZimorodok = question.Question{ID: "q001", Query: "зимородок редактор чай"}
)

func run(t *testing.T, c *cell, q question.Question) retrieve.Candidates {
	t.Helper()
	got, err := retrieve.Retrieve(context.Background(), c.spy, retrieve.DefaultH1(), c.b, c.id, c.key, q)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	return got
}

func TestG03DefaultH1IsTheAcceptedPolicy(t *testing.T) {
	p := retrieve.DefaultH1()
	if p.Strategy != model.StrategyDenseRerankV1 || p.DenseTopK != 50 || p.LexicalTopK != 0 || p.MaxPairs != 50 ||
		p.RecallItems != 20 || p.RecallMaxTokens != 65536 || p.SearchItems != 50 || p.SearchMaxTokens != 65536 ||
		p.EvidenceRefs != 5 || p.EvidenceMaxDepth != 8 || p.EvidenceMaxItems != 10 || p.EvidenceBytes != 16384 ||
		p.ContextCapBytes != 16384 || strings.Join(p.PackOrder, ",") != "raw,memory,evidence" {
		t.Fatalf("policy %+v", p)
	}
	if !p.ID().Valid() || p.ID() != retrieve.DefaultH1().ID() {
		t.Fatal("policy id")
	}
	q := retrieve.DefaultH1()
	q.ContextCapBytes++
	if q.ID() == p.ID() {
		t.Fatal("policy id ignores fields")
	}
	sp := p.SearchProfile("e", "r")
	if sp.CandidatePolicy != model.CandidatePolicyDenseRerankV1 || sp.DenseTopK != 50 || sp.MaxPairs != 50 || sp.EmbeddingProfileID != "e" || sp.RerankerProfileID != "r" {
		t.Fatalf("search profile %+v", sp)
	}
}

func TestG03RawArmSearchesOnceAndOpensExactSpans(t *testing.T) {
	c := newCell(t, rawKey, "", 0, false)
	got := run(t, c, qZimorodok)
	if c.spy.calls["search"] != 1 || c.spy.calls["recall"] != 0 || c.spy.calls["evidence"] != 0 || c.spy.calls["openspan"] < 1 {
		t.Fatalf("raw calls %v", c.spy.calls)
	}
	r := c.spy.seReqs[0]
	if r.Query != qZimorodok.Query || r.Strategy != model.StrategyDenseRerankV1 || r.MaxItems != 50 || r.MaxTokens != 65536 || r.SpaceID != g3fx.Space {
		t.Fatalf("search request %+v", r)
	}
	if len(got.Raw) == 0 || len(got.Memory) != 0 || len(got.Evidence) != 0 {
		t.Fatalf("candidates %+v", got)
	}
	for _, it := range got.Raw {
		if it.Span.EventID == "" || it.Text == "" || it.Role == "" || it.Time.At == nil || it.Time.Precision != model.PrecisionInstant {
			t.Fatalf("raw item lost exact ref/role/time: %+v", it)
		}
		if len(it.Text) != it.Span.End-it.Span.Start {
			t.Fatalf("span %+v text %q", it.Span, it.Text)
		}
	}
}

func TestG03RawIsIndependentOfExtractor(t *testing.T) {
	plain := run(t, newCell(t, rawKey, "", 0, false), qZimorodok)
	tc := newCell(t, hybridKey, "terra", 0, false)
	braw := tc.b
	braw.Extraction = store.ExtractionPin{}
	rawID, err := store.Build(context.Background(), tc.svc, braw, rawKey)
	if err != nil {
		t.Fatal(err)
	}
	withBeliefs, err := retrieve.Retrieve(context.Background(), tc.spy, retrieve.DefaultH1(), braw, rawID, rawKey, qZimorodok)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(plain.Raw)
	b, _ := json.Marshal(withBeliefs.Raw)
	if string(a) != string(b) || len(plain.Raw) == 0 {
		t.Fatalf("raw changed with the extractor:\n%s\n%s", a, b)
	}
	if tc.spy.calls["recall"] != 0 || tc.spy.calls["evidence"] != 0 {
		t.Fatalf("raw touched memory: %v", tc.spy.calls)
	}
}

func TestG03MemoryArmOnlyRecalls(t *testing.T) {
	c := newCell(t, memKey, "terra", 0, false)
	got := run(t, c, question.Question{ID: "q002", Query: "владелец любит зелёный чай редактор vim"})
	if c.spy.calls["recall"] != 1 || c.spy.total() != 1 {
		t.Fatalf("memory calls %v", c.spy.calls)
	}
	r := c.spy.rcReqs[0]
	if len(r.Queries) != 1 || r.Queries[0] != "владелец любит зелёный чай редактор vim" || r.Strategy != model.StrategyDenseRerankV1 || r.MaxItems != 20 || r.MaxTokens != 65536 {
		t.Fatalf("recall request %+v", r)
	}
	if len(got.Memory) != 2 || len(got.Raw) != 0 || len(got.Evidence) != 0 {
		t.Fatalf("candidates %+v", got)
	}
	var day, instant bool
	for _, m := range got.Memory {
		if m.Ref.ID == "" || m.Text == "" || m.Status == "" || m.Attribution != model.AttributionUser {
			t.Fatalf("memory item %+v", m)
		}
		if m.OccurredAtPrecision == model.PrecisionDay && m.OccurredAt != nil && len(m.Scope.Entities) == 1 {
			day = true
		}
		if m.ValidFromPrecision == model.PrecisionInstant && m.ValidUntil != nil && m.ValidUntilPrecision == "" && m.Scope.Global {
			instant = true
		}
	}
	if !day || !instant {
		t.Fatalf("times/precision/scope not carried: %+v", got.Memory)
	}
}

func TestG03HybridRunsH1WithoutHiddenCalls(t *testing.T) {
	c := newCell(t, hybridKey, "terra", 0, false)
	got := run(t, c, question.Question{ID: "q003", Query: "владелец любит зелёный чай редактор vim зимородок"})
	nRecall := len(got.Memory)
	if nRecall == 0 {
		t.Fatal("recall empty")
	}
	wantEv := nRecall
	if wantEv > 5 {
		wantEv = 5
	}
	if c.spy.calls["recall"] != 1 || c.spy.calls["search"] != 1 || c.spy.calls["evidence"] != wantEv {
		t.Fatalf("hybrid calls %v (recall items %d)", c.spy.calls, nRecall)
	}
	for _, e := range c.spy.evReqs {
		if e.MaxDepth != 8 || e.MaxItems != 10 || e.MaxBytes != 16384 || e.Cursor != "" {
			t.Fatalf("evidence request %+v", e)
		}
	}
	if len(got.Raw) == 0 || len(got.Evidence) == 0 {
		t.Fatalf("hybrid candidates %+v", got)
	}
	for _, e := range got.Evidence {
		if e.Span.EventID == "" || e.Text == "" || e.ViaMemory.ID == "" {
			t.Fatalf("evidence item %+v", e)
		}
	}
	// the opaque order of memory refs drives evidence: the first Recall refs are the ones read
	for i, e := range c.spy.evReqs {
		if e.Ref != got.Memory[i].Ref {
			t.Fatalf("evidence ref %d is not recall rank %d", i, i)
		}
	}
}

func TestG02RequestsNeverCarryGoldOrCategories(t *testing.T) {
	c := newCell(t, hybridKey, "terra", 0, false)
	_ = run(t, c, qZimorodok)
	all := strings.Join(c.spy.reqs, "\n")
	for _, leak := range []string{g3fx.SentinelGold, g3fx.SentinelCase, "user_fact", "category", "answerab", "split", "cal-Q"} {
		if strings.Contains(all, leak) {
			t.Fatalf("request leaks %q:\n%s", leak, all)
		}
	}
}
