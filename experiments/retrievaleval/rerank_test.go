package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

type diagnosticReranker struct{ preferGold, fail bool }

func (*diagnosticReranker) Profile() model.RerankerProfile {
	p := rrfake.New().Profile()
	p.Provider = "synthetic-test-only"
	p.ID = model.RerankerProfileID(p)
	return p
}
func (r *diagnosticReranker) Rerank(_ context.Context, _ string, docs []string) ([]float64, model.RerankUsage, error) {
	calls, total := int64(3), int64(33)
	u := model.RerankUsage{Calls: &calls, TotalTokens: &total}
	if r.fail {
		return nil, u, errors.New("PRIVATE_PROVIDER_PAYLOAD")
	}
	s := make([]float64, len(docs))
	for i, d := range docs {
		if (d == "gold" && r.preferGold) || (d == "d0" && !r.preferGold) {
			s[i] = 1
		}
	}
	return s, u, nil
}

func TestRerankEvalSeparatesCandidateSupportBudgetedHitAndSpend(t *testing.T) {
	var conversations []any
	for i, text := range []string{"d0", "gold", "NEEDLE_7"} {
		conversations = append(conversations, map[string]any{"id": fmt.Sprintf("conv-%d", i), "mapping": map[string]any{"m": map[string]any{"id": "m", "message": map[string]any{"id": "m", "author": map[string]any{"role": "user"}, "create_time": 1793491200 + i, "content": map[string]any{"content_type": "text", "parts": []string{text}}}}}})
	}
	data, _ := json.Marshal(conversations)
	spec := CorpusSpec{ID: "rr", Provider: "chatgpt", Origin: "synthetic-rr", Space: "personal", Path: "corpus.json", SHA256: digest(data)}
	s := &Suite{Manifest: Manifest{Schema: SuiteSchema, ID: "rerank-oracle", Synthetic: true, Corpora: []CorpusSpec{spec}, Limit: 1}, Corpora: map[string]Corpus{"rr": {Spec: spec, Data: data}}, Cases: []Case{{ID: "positive", Family: "ranking", Split: "dev", Kind: "search", Corpus: "rr", Query: "NEEDLE_7", Supports: [][]SourceKey{{{Conversation: "conv-1", Event: "m", Span: &SupportSpan{Part: 0, Start: 0, End: 4, Text: "gold"}}}}}, {ID: "absent", Family: "absent", Split: "dev", Kind: "search", Corpus: "rr", Query: "other", NoMatch: true}}}
	baseline := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB1})
	if baseline.Failed() {
		t.Fatal(baseline.Markdown())
	}
	for _, strategy := range []model.SearchStrategy{model.StrategyRerankV1, model.StrategyDenseRerankV1} {
		for _, preferGold := range []bool{false, true} {
			em, rr := &diagnosticVectors{}, &diagnosticReranker{preferGold: preferGold}
			p := CandidateSearchProfile(em.Profile(), rr.Profile(), strategy)
			opts := RetrievalOptions{Profile: ProfileB3BGE, Strategy: strategy, Embedder: em, Reranker: rr, SearchProfile: &p, ExpectedManifests: baseline.Manifest.ChunkManifests}
			r := RunRetrieval(context.Background(), s, opts)
			if r.Failed() || len(r.Cases) != 2 {
				t.Fatal(r.Markdown(), r.Cases)
			}
			positive := r.Cases[0]
			if positive.SearchMS == nil || positive.RankMetrics[1].Hit == nil || *positive.RankMetrics[1].Hit != preferGold {
				t.Fatal("search timing or rank metrics missing", positive)
			}
			d := positive.RerankDiagnostic
			if d == nil || d.Candidates != 3 || d.CandidateSupport.Hit == nil || !*d.CandidateSupport.Hit || d.CandidateSupport.CompleteSupport == nil || !*d.CandidateSupport.CompleteSupport || positive.Metrics.Hit == nil || *positive.Metrics.Hit != preferGold {
				t.Fatalf("candidate vs final: %+v %+v", positive, d)
			}
			if r.Manifest.Reranker.ID != rr.Profile().ID || r.Manifest.SearchProfile.ID != p.ID || *r.Manifest.RerankUsage.Calls != 6 || *r.Manifest.RerankUsage.TotalTokens != 66 || r.Manifest.RerankUsage.InputTokens != nil || *positive.ProviderUsage.Calls != 1 {
				t.Fatal("usage/profile lost", r.Manifest)
			}
			if r.Cases[1].Metrics.CorrectAbsence != nil || r.Cases[1].RerankDiagnostic.CandidateSupport.Hit != nil {
				t.Fatal("absent support scored as absence")
			}
			rr.fail = true
			bad := RunRetrieval(context.Background(), s, opts)
			if !bad.Failed() || len(bad.Cases) != 2 || *bad.Manifest.RerankUsage.TotalTokens != 66 {
				t.Fatal("failure spending/denominator lost")
			}
			for _, c := range bad.Cases {
				if c.Metrics.Hit != nil || c.RerankDiagnostic.CandidateSupport.Hit != nil || c.ErrorCode != "rerank_incomplete" || len(c.Evidence.Hits) != 0 {
					t.Fatalf("failed result scored: %+v", c)
				}
			}
			b, _ := json.Marshal(bad)
			if strings.Contains(string(b), "PRIVATE_PROVIDER_PAYLOAD") {
				t.Fatal("provider text leaked")
			}
		}
	}
}

func TestFakeRerankEvalHasNoQualityAndRejectsUnselectedConfiguration(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	s.Cases = s.Cases[:2]
	for _, strategy := range []model.SearchStrategy{model.StrategyRerankV1, model.StrategyDenseRerankV1} {
		r := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3Contract, Strategy: strategy})
		if r.Failed() || r.Manifest.Reranker.Provider != "fake" {
			t.Fatal(r.Markdown(), r.Cases)
		}
		for _, c := range r.Cases {
			if c.Metrics.Hit != nil || c.RerankDiagnostic.CandidateSupport.Hit != nil || c.RerankDiagnostic.Usage.Calls == nil {
				t.Fatal("fake scored", c)
			}
		}
	}
	r := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3Contract, Strategy: model.StrategyDenseOnlyV1, Reranker: rrfake.New()})
	if !r.Failed() || len(r.Indexes) > 0 || r.Cases[0].ErrorCode != "unselected_reranker_configuration" {
		t.Fatal("unused reranker silently accepted")
	}
}
