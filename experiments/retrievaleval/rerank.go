package eval

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
)

// RerankDiagnostic separates candidate availability from final, budgeted hits.
// CandidateSupport uses the same complete-byte-range oracle as final Metrics,
// over the authorized submitted pool (not denied or stale projection rows).
// It is null for absent-support probes, failed calls, and contract-only fakes.
// ElapsedMS measures the complete adapter algorithm, including discarded parent
// requests and child requests, not an individual HTTP call or gold checking.
type RerankDiagnostic struct {
	Usage            model.RerankUsage `json:"usage"`
	ElapsedMS        float64           `json:"elapsed_ms"`
	Candidates       int               `json:"candidates"`
	CandidateSupport Metrics           `json:"candidate_support"`
}

func rerankStrategy(s model.SearchStrategy) bool {
	return s == model.StrategyRerankV1 || s == model.StrategyDenseRerankV1
}

func knownZeroRerankUsage() model.RerankUsage {
	var calls, total, input int64
	return model.RerankUsage{Calls: &calls, TotalTokens: &total, InputTokens: &input}
}

func addRerankUsage(total *model.RerankUsage, term model.RerankUsage) {
	addUsage(&total.Calls, term.Calls)
	addUsage(&total.TotalTokens, term.TotalTokens)
	addUsage(&total.InputTokens, term.InputTokens)
}

type rerankMeter struct {
	rerank.Reranker
	usage   model.RerankUsage
	elapsed float64
}

func (m *rerankMeter) Rerank(ctx context.Context, query string, docs []string) ([]float64, model.RerankUsage, error) {
	start := time.Now()
	s, u, err := m.Reranker.Rerank(ctx, query, docs)
	m.elapsed += float64(time.Since(start).Microseconds()) / 1000
	addRerankUsage(&m.usage, u)
	return s, u, err
}

func (m *rerankMeter) take() *RerankDiagnostic {
	d := &RerankDiagnostic{Usage: m.usage, ElapsedMS: m.elapsed}
	m.usage, m.elapsed = knownZeroRerankUsage(), 0
	return d
}

// CandidateSearchProfile fixes the preregistered 50+50/100 or dense 50/50
// candidate arm. Caller validates the adapters and profile before running it.
func CandidateSearchProfile(ep model.EmbeddingProfile, rp model.RerankerProfile, strategy model.SearchStrategy) model.SearchProfile {
	p := model.SearchProfile{EmbeddingProfileID: model.EmbeddingProfileID(ep), RerankerProfileID: model.RerankerProfileID(rp), CandidatePolicy: string(strategy), DenseTopK: 50, MaxPairs: 50}
	if strategy == model.StrategyRerankV1 {
		p.LexicalTopK, p.MaxPairs = 50, 100
	}
	p.ID = model.SearchProfileID(p)
	return p
}

func measureCandidateSupport(ctx context.Context, e *environment, corpus Corpus, c Case, d *RerankDiagnostic) error {
	d.Candidates = len(e.candidates)
	metrics, err := spanPoolMetrics(ctx, e, corpus, c, e.candidates)
	d.CandidateSupport = metrics
	return err
}

func spanPoolMetrics(ctx context.Context, e *environment, corpus Corpus, c Case, spans []model.SpanRef) (Metrics, error) {
	if e.profile == ProfileB3Contract || c.NoMatch {
		return Metrics{}, nil
	}
	page := searchPage{Evidence: &model.SearchEvidenceResult{Hits: []model.EvidenceHit{{Spans: spans}}}}
	hit, complete, partial := false, false, false
	for _, set := range c.Supports {
		whole := true
		for _, key := range set {
			ref, err := lookup(ctx, e.service, corpus, key)
			if err != nil {
				return Metrics{}, fmt.Errorf("gold_source_missing")
			}
			covered, partly, err := exactSupportCovered(ctx, e, ref, key.Span, page)
			if err != nil {
				return Metrics{}, err
			}
			hit, partial, whole = hit || covered, partial || partly, whole && covered
		}
		complete = complete || whole
	}
	return Metrics{Hit: &hit, CompleteSupport: &complete, PartialSupport: &partial}, nil
}

func measureRankMetrics(ctx context.Context, e *environment, corpus Corpus, c Case, limit int, r *Result) error {
	if r.Evidence == nil {
		return nil
	}
	r.RankMetrics = map[int]Metrics{}
	for _, k := range []int{1, 3, 5} {
		if k > limit {
			continue
		}
		var spans []model.SpanRef
		for _, hit := range r.Evidence.Hits[:min(k, len(r.Evidence.Hits))] {
			spans = append(spans, hit.Spans...)
		}
		m, err := spanPoolMetrics(ctx, e, corpus, c, spans)
		if err != nil {
			return err
		}
		r.RankMetrics[k] = m
	}
	return nil
}

func writeRerankMarkdown(b *strings.Builder, cases []Result) {
	positives, observed, hits, complete := 0, 0, 0, 0
	for _, c := range cases {
		if c.AbsentSupport {
			continue
		}
		positives++
		if c.Outcome != "measured" || c.RerankDiagnostic == nil || c.RerankDiagnostic.CandidateSupport.Hit == nil {
			continue
		}
		observed++
		if *c.RerankDiagnostic.CandidateSupport.Hit {
			hits++
		}
		if c.RerankDiagnostic.CandidateSupport.CompleteSupport != nil && *c.RerankDiagnostic.CandidateSupport.CompleteSupport {
			complete++
		}
	}
	fmt.Fprintf(b, "\nRerank candidate support (authorized submitted spans): at least one complete gold span %d/%d positives; a complete gold support set %d/%d. Measured %d/%d; failures remain in the denominator. Per-case JSON separates full-adapter latency and usage (including discarded requests) from embedding usage. This is pool recall, not final retrieval quality or calibrated absence.\n", hits, positives, complete, positives, observed, positives)
}
