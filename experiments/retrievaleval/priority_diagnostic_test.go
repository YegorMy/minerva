package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
)

type queryCounter struct {
	embed.Embedder
	calls int
}

type diagnosticVectors struct{ queryCalls int }

func (*diagnosticVectors) Profile() model.EmbeddingProfile {
	p := fake.New().Profile()
	p.Provider, p.Dimensions = "synthetic-diagnostic-vectors", 2
	p.ID = model.EmbeddingProfileID(p)
	return p
}

func (e *diagnosticVectors) Embed(_ context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	byText := map[string][]float32{"d0": {1, 0}, "d1": {0.96, 0.28}, "d2": {0.8, 0.6}, "d3": {0.6, 0.8}, "gold": {0, 1}, "NEEDLE_7": {-1, 0}}
	var out [][]float32
	for _, text := range texts {
		if kind == embed.KindQuery {
			e.queryCalls++
			out = append(out, []float32{1, 0})
		} else {
			out = append(out, byText[text])
		}
	}
	calls, tokens := int64(1), int64(0)
	return out, model.Usage{Calls: &calls, InputTokens: &tokens}, nil
}

func TestPriorityDiagnosticMeasuresGoldRescueAndDisplacement(t *testing.T) {
	var conversations []any
	for i, text := range []string{"d0", "d1", "d2", "d3", "gold", "NEEDLE_7"} {
		conversations = append(conversations, map[string]any{"id": fmt.Sprintf("conv-%d", i), "mapping": map[string]any{
			"m": map[string]any{"id": "m", "message": map[string]any{"id": "m", "author": map[string]any{"role": "user"}, "create_time": 1793491200 + i, "content": map[string]any{"content_type": "text", "parts": []string{text}}}},
		}})
	}
	data, err := json.Marshal(conversations)
	if err != nil {
		t.Fatal(err)
	}
	spec := CorpusSpec{ID: "diag", Provider: "chatgpt", Origin: "synthetic-diag", Space: "personal", Path: "corpus.json", SHA256: digest(data)}
	s := &Suite{Manifest: Manifest{Schema: SuiteSchema, ID: "diag", Synthetic: true, Corpora: []CorpusSpec{spec}, Limit: 5}, Corpora: map[string]Corpus{"diag": {Spec: spec, Data: data}}}
	for _, tc := range []struct {
		id, text string
		conv     int
	}{{"displacement", "gold", 4}, {"rescue", "NEEDLE_7", 5}} {
		s.Cases = append(s.Cases, Case{ID: tc.id, Family: "synthetic-ranking", Split: "dev", Kind: "search", Corpus: spec.ID, Query: "NEEDLE_7", Language: "en", Supports: [][]SourceKey{{{Conversation: fmt.Sprintf("conv-%d", tc.conv), Event: "m", Span: &SupportSpan{Part: 0, Start: 0, End: len(tc.text), Text: tc.text}}}}})
	}
	baseline := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB1})
	if baseline.Failed() {
		t.Fatal(baseline.Markdown(), baseline.Cases)
	}
	emb := &diagnosticVectors{}
	r := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3BGE, Strategy: model.StrategyDenseIdentifierPriorityV1, Embedder: emb, ExpectedManifests: baseline.Manifest.ChunkManifests})
	if r.Failed() || emb.queryCalls != 2 {
		t.Fatal(r.Markdown(), r.Cases, emb.queryCalls)
	}
	for i, c := range r.Cases {
		d := c.PriorityDiagnostic
		wantGold := i == 1
		if d == nil || !d.RuleApplied || !d.Moved || d.PromotedIsGold == nil || *d.PromotedIsGold != wantGold || d.DisplacedGold == nil || *d.DisplacedGold == wantGold || d.DenseCompleteSupport == nil || *d.DenseCompleteSupport == wantGold || c.Metrics.CompleteSupport == nil || *c.Metrics.CompleteSupport != wantGold {
			t.Fatal("incorrect gold rescue/displacement diagnostic", c)
		}
		if c.ProviderUsage.Calls == nil || *c.ProviderUsage.Calls != 1 {
			t.Fatal("reference repeated provider call")
		}
	}
}

func (c *queryCounter) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	c.calls++
	return c.Embedder.Embed(ctx, kind, texts)
}

func TestQueryMemoIsCaseLocalAndDoesNotReplayDocumentsOrAliasVectors(t *testing.T) {
	counter := &queryCounter{Embedder: fake.New()}
	m := &queryMemo{Embedder: counter}
	ctx := context.Background()
	a, _, err := m.Embed(ctx, embed.KindQuery, []string{"API_7"})
	if err != nil {
		t.Fatal(err)
	}
	want := cloneVectors(a)
	a[0][0] = 99
	b, u, err := m.Embed(ctx, embed.KindQuery, []string{"API_7"})
	if err != nil || counter.calls != 1 || !reflect.DeepEqual(b, want) || u.Calls == nil || *u.Calls != 0 {
		t.Fatal("memo repeated request or exposed mutable cached vector", err)
	}
	if _, _, err = m.Embed(ctx, embed.KindDocument, []string{"API_7"}); err != nil || counter.calls != 2 {
		t.Fatal("document embedding was memoized")
	}
	m.reset()
	if _, _, err = m.Embed(ctx, embed.KindQuery, []string{"API_7"}); err != nil || counter.calls != 3 {
		t.Fatal("query vector leaked across case boundary")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err = m.Embed(cancelled, embed.KindQuery, []string{"API_7"}); err == nil || counter.calls != 3 {
		t.Fatal("memo bypassed cancellation")
	}
}

func TestIdentifierDiagnosticsUseSameVectorAndKeepFakeUnscored(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	r := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3Contract, Strategy: model.StrategyDenseIdentifierPriorityV1})
	if r.Failed() {
		t.Fatal(r.Markdown(), r.Cases)
	}
	eligible := 0
	for _, c := range r.Cases {
		d := c.PriorityDiagnostic
		if d == nil || d.DenseOutcome != "passed" || d.DenseEvidence == nil || d.DenseEvidence.Coverage.Strategy != model.StrategyDenseOnlyV1 || d.DenseElapsedMS <= 0 {
			t.Fatal("missing matched dense reference", c)
		}
		if d.RuleEligible {
			eligible++
		}
		if d.PromotedIsGold != nil || d.DenseCompleteSupport != nil || d.DisplacedGold != nil || c.Metrics.Hit != nil {
			t.Fatal("fake scored as semantic quality", d)
		}
		if c.ProviderUsage == nil || c.ProviderUsage.Calls == nil || *c.ProviderUsage.Calls != 1 {
			t.Fatal("dense reference made another provider call", c.ProviderUsage)
		}
		if !d.RuleApplied && !reflect.DeepEqual(c.Evidence.Hits, d.DenseEvidence.Hits) {
			t.Fatal("unapplied priority changed dense output")
		}
	}
	if eligible == 0 {
		t.Fatal("fixture did not exercise identifiers")
	}
}
