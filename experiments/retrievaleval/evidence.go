package eval

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
)

const (
	ProfileB0         = "B0"
	ProfileB1         = "B1"
	ProfileB3Contract = "B3-contract"
	evidenceBudget    = 8192
)

func ValidProfile(p string) bool {
	return p == ProfileB0 || p == ProfileB1 || p == ProfileB3Contract
}

func (r *Report) setProfile(p string) {
	if p == ProfileB0 {
		return
	}
	r.Manifest.Profile = p
	r.Manifest.Strategy = model.StrategyHybridRRFV1
	budget := evidenceBudget
	r.Manifest.MaxTokens = &budget
	r.Manifest.Limitations = []string{
		"Synthetic source retrieval only; no answering model. B1 combines literal and normalized lexical routes.",
		"B0 emits events; B1/B3-contract emit spans. The runs are not a token-matched quality comparison.",
		"Budget tokenizer utf8-bytes@1 counts serialized EvidenceHit JSON bytes, excluding the envelope; not LLM tokens.",
		"Only pinned synthetic corpora are imported; no private databases or network providers are used.",
		"Latency includes temporary import and index builds; RSS, index size and provider usage are unmeasured.",
		"Pinned Snowball stemming is not lemmatization; память and памяти do not share a stem. No fixture-specific rewrite is used.",
		"Coverage records generation/profile IDs and watermarks. Bounds are versioned by the projection profile; returned spans are recorded, not a complete chunk manifest.",
	}
	if p == ProfileB3Contract {
		r.Manifest.Limitations = append(r.Manifest.Limitations, "Fake embeddings test contracts only. All retrieval quality metrics, including correct absence, remain null. Real B3 quality evaluation requires a selected real embedder and a complete shared chunk manifest.")
	}
}

func (e *environment) open(ctx context.Context, dir string) (*minerva.Service, error) {
	var opts []minerva.Option
	if e.embedder != nil {
		opts = append(opts, minerva.WithEmbedder(e.embedder))
	} else if e.profile == ProfileB3Contract {
		opts = append(opts, minerva.WithEmbedder(fake.New()))
	}
	if e.reranker != nil && e.searchProfile != nil {
		opts = append(opts, minerva.WithReranker(e.reranker, *e.searchProfile), minerva.WithRerankObserver(func(spans []model.SpanRef) { e.candidates = spans }))
	}
	return minerva.Open(ctx, dir, opts...)
}

func (e *environment) buildIndexes(ctx context.Context, c Corpus, instance string, r *Result) error {
	if e.profile == ProfileB0 {
		return nil
	}
	kinds := []model.GenerationKind{model.GenerationLexical}
	if e.profile == ProfileB3Contract {
		kinds = append(kinds, model.GenerationVector)
	}
	for _, kind := range kinds {
		gen, err := e.service.BuildEvidenceIndex(ctx, owner, model.BuildRequest{
			SpaceID: c.Spec.Space, Kind: kind, ExpectedActive: e.active[kind],
		})
		if err != nil {
			return errors.New("evidence_build")
		}
		r.check("published_generation", gen.ID != "" && gen.State == model.GenerationReady && gen.Kind == kind && gen.SpaceID == c.Spec.Space && gen.ProjectionProfileID != "" && gen.Documents != nil)
		if kind == model.GenerationVector {
			r.check("complete_vector_generation", gen.EmbeddingProfileID == fake.New().Profile().ID && gen.Vectors != nil && gen.Documents != nil && *gen.Vectors == *gen.Documents)
		}
		e.active[kind] = gen.ID
		r.Builds = append(r.Builds, IndexBuild{Instance: instance, Generation: gen})
	}
	return nil
}

type searchPage struct {
	model.SearchPage
	Evidence *model.SearchEvidenceResult
	SearchMS float64
}

func search(ctx context.Context, e *environment, c Corpus, query string, limit int) (searchPage, error) {
	if e.profile == ProfileB0 {
		page, err := e.service.SearchSources(ctx, owner, model.SearchQuery{Text: query, SpaceID: c.Spec.Space, Provider: c.Spec.Provider, Limit: limit})
		return searchPage{SearchPage: page}, err
	}
	req := model.SearchEvidenceRequest{SpaceID: c.Spec.Space, Query: query, MaxItems: limit, MaxTokens: evidenceBudget, Strategy: e.strategy}
	if e.sharedRetrieval {
		req.LexicalGeneration = e.active[model.GenerationLexical]
		req.VectorGeneration = e.active[model.GenerationVector]
	}
	start := time.Now()
	evidence, err := e.service.SearchEvidence(ctx, owner, req)
	searchMS := float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		return searchPage{Evidence: &evidence, SearchMS: searchMS}, err
	}
	page := searchPage{SearchPage: model.SearchPage{Status: evidence.Status, Route: "evidence-rrf-v1", Truncated: evidence.Coverage.Truncated}, Evidence: &evidence, SearchMS: searchMS}
	if evidence.Coverage.Strategy == model.StrategyDenseOnlyV1 {
		page.Route = "evidence-dense-only-v1"
	} else if evidence.Coverage.Strategy == model.StrategyDenseIdentifierPriorityV1 {
		page.Route = "evidence-dense-identifier-priority-v1"
	} else if rerankStrategy(evidence.Coverage.Strategy) {
		page.Route = "evidence-" + string(evidence.Coverage.Strategy)
	}
	for _, hit := range evidence.Hits {
		for _, span := range hit.Spans {
			// Public source reads verify immutable byte locations, current revision,
			// and instance-local identity independently of projection text.
			if err := span.ValidateShape(); err != nil {
				return searchPage{}, errors.New("evidence_span_shape")
			}
			quote, err := e.service.OpenSpan(ctx, owner, span)
			if err != nil {
				return searchPage{}, errors.New("evidence_span_open")
			}
			ref := model.SourceRef{EventID: span.EventID, Revision: span.Revision}
			event, err := e.service.OpenSource(ctx, owner, ref)
			if err != nil {
				return searchPage{}, errors.New("evidence_source_open")
			}
			conv, err := e.service.OpenConversation(ctx, owner, event.ConversationID)
			if err != nil || conv.SpaceID != c.Spec.Space {
				return searchPage{}, errors.New("evidence_scope")
			}
			current, err := lookup(ctx, e.service, c, SourceKey{Conversation: conv.ExternalID, Event: event.ExternalID})
			if err != nil || current.EventID != ref.EventID || current.Revision != ref.Revision {
				return searchPage{}, errors.New("evidence_current_revision")
			}
			if span.PartIndex >= len(event.Parts) || span.End > len(event.Parts[span.PartIndex].Text) {
				return searchPage{}, errors.New("evidence_bounds")
			}
			text := event.Parts[span.PartIndex].Text[span.Start:span.End]
			if quote.Text != text || quote.Ref != span || !utf8.ValidString(text) {
				return searchPage{}, errors.New("evidence_quote_bytes")
			}
			page.Results = append(page.Results, model.Hit{Ref: ref})
		}
	}
	return page, nil
}

// An unrelated KNN candidate is not a lexical hit. Isolation probes still inspect
// all vector spans through search, but their literal-absence oracle uses only
// the routes for which that oracle is meaningful.
func literalResults(page searchPage) []model.Hit {
	if page.Evidence == nil {
		return page.Results
	}
	var hits []model.Hit
	for _, h := range page.Evidence.Hits {
		if !slices.Contains(h.Routes, "exact") && !slices.Contains(h.Routes, "lexical") {
			continue
		}
		for _, s := range h.Spans {
			hits = append(hits, model.Hit{Ref: model.SourceRef{EventID: s.EventID, Revision: s.Revision}})
		}
	}
	return hits
}

func checkEvidenceSearch(ctx context.Context, e *environment, c Corpus, query string, limit int, page searchPage, r *Result) error {
	p := page.Evidence
	strategy := e.strategy
	if !strategy.Concrete() {
		return errors.New("invalid_search_strategy")
	}
	r.check("effective_strategy", p.Coverage.Strategy == strategy)
	if rerankStrategy(strategy) {
		rc := p.Coverage.Rerank
		if rc == nil || rc.Validate() != nil || rc.Status != model.RerankOK {
			return errors.New("rerank_incomplete")
		}
		r.check("rerank_profile_binding", e.searchProfile != nil && p.Coverage.SearchProfileID == e.searchProfile.ID && rc.ProfileID == e.searchProfile.RerankerProfileID)
		r.check("rerank_candidate_accounting", rc.CandidatesSubmitted == len(e.candidates))
	}
	r.check("evidence_snapshot", p.Coverage.Snapshot != "")
	r.check("budget_identity", p.Limits.Tokenizer == "utf8-bytes@1" && p.Limits.MaxTokens == evidenceBudget && p.Limits.MaxItems == limit)
	bytes := 0
	for i, h := range p.Hits {
		b, err := json.Marshal(h)
		if err != nil {
			return errors.New("evidence_encoding")
		}
		bytes += len(b)
		r.check("rank_and_provenance", h.Rank == i+1 && len(h.Routes) > 0 && len(h.Spans) == 1)
		if strategy == model.StrategyDenseOnlyV1 || strategy == model.StrategyDenseRerankV1 {
			r.check("dense_only_provenance", slices.Equal(h.Routes, []string{"vector"}))
		}
	}
	r.check("emitted_counts", p.Limits.ItemsEmitted == len(p.Hits) && p.Limits.TokensEmitted == bytes && bytes <= evidenceBudget && len(p.Hits) <= limit)
	if p.Coverage.Truncated {
		r.check("explained_truncation", p.Coverage.TruncationReason != "" && p.Coverage.NoContinuation != "")
	}
	for _, kind := range []string{"exact", "lexical", "vector"} {
		found := false
		for _, route := range p.Coverage.Routes {
			if route.Name != kind {
				continue
			}
			found = true
			idDisabled := strategy == model.StrategyDenseIdentifierPriorityV1 && (kind == "exact" || (kind == "lexical" && route.Status == model.RouteStatusDisabled))
			rrDisabled := rerankStrategy(strategy) && (kind == "exact" || (kind == "lexical" && strategy == model.StrategyDenseRerankV1))
			if (strategy == model.StrategyDenseOnlyV1 && kind != "vector") || idDisabled || rrDisabled {
				r.check("route_disabled_"+kind, route.Status == model.RouteStatusDisabled && route.Detail == model.RouteDetailNotSelected && route.GenerationID == "" && route.ProfileID == "")
			} else if kind == "vector" && e.profile == ProfileB1 {
				r.check("vector_unavailable", route.Status == "unavailable")
			} else {
				ready := route.Status == "ok"
				if rerankStrategy(strategy) && route.Status == "partial" {
					ready = route.Detail == "candidate_limit" && slices.Contains(strings.Split(p.Coverage.TruncationReason, ","), kind+"_candidates")
				}
				if strategy == model.StrategyDenseIdentifierPriorityV1 && kind == "lexical" && route.Status == "partial" {
					ready = route.Detail == "candidate_limit" && slices.Contains(strings.Split(p.Coverage.TruncationReason, ","), "identifier_candidates")
				}
				r.check("route_ready_"+kind, ready && route.ProfileID != "")
				if kind != "exact" {
					r.check("generation_pinned_"+kind, route.GenerationID == e.active[model.GenerationKind(kind)])
				}
				if strategy != model.StrategyHybridRRFV1 && !ready {
					return errors.New("selected_" + kind + "_incomplete")
				}
			}
		}
		r.check("reported_route_"+kind, found)
		if strategy != model.StrategyHybridRRFV1 && kind == "vector" && !found {
			return errors.New("selected_vector_missing")
		}
	}
	if len(p.Hits) > 0 && !e.sharedRetrieval {
		small, err := e.service.SearchEvidence(ctx, owner, model.SearchEvidenceRequest{SpaceID: c.Spec.Space, Query: query, MaxItems: limit, MaxTokens: 1, Strategy: strategy})
		if err != nil {
			return errors.New("budget_probe")
		}
		r.check("insufficient_budget_is_not_absence", len(small.Hits) == 0 && small.Status == "budget_exhausted" && small.Coverage.Truncated && small.Coverage.TruncationReason != "" && small.Limits.TokensEmitted == 0)
	}
	return nil
}
