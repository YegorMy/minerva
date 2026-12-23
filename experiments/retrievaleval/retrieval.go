package eval

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

const ProfileB3BGE = "B3-bge"
const ProfileB3Voyage = "B3-voyage"
const ProfileB3Qwen = "B3-qwen"

// EmbeddingRunDetails records the selected provider's request/output policy.
type EmbeddingRunDetails struct {
	Adapter          string `json:"adapter"`
	OutputDType      string `json:"output_dtype"`
	InputTypePolicy  string `json:"input_type_policy"`
	TruncationPolicy string `json:"truncation_policy"`
	ServerVersion    string `json:"server_version,omitempty"`
	MetadataSource   string `json:"metadata_source,omitempty"`
}

// RetrievalOptions selects a read-only query experiment on fresh synthetic
// stores. Real embedding runs must supply expected chunk digests from a baseline.
type RetrievalOptions struct {
	ProviderDetails *EmbeddingRunDetails
	Profile         string
	// Strategy must be concrete. Empty pins hybrid-rrf-v1 for every profile;
	// auto-v1 is refused so index availability cannot change an experiment.
	Strategy          model.SearchStrategy
	CodeRevision      string
	Embedder          embed.Embedder
	Reranker          rerank.Reranker
	SearchProfile     *model.SearchProfile
	ExpectedManifests map[string]string
	Observe           func(Result)
}

type CorpusIndex struct {
	ErrorCode   string                     `json:"error_code,omitempty"`
	ErrorReason string                     `json:"error_reason,omitempty"`
	CorpusID    string                     `json:"corpus_id"`
	Manifest    model.ChunkManifestSummary `json:"chunk_manifest"`
	Generations []model.GenerationManifest `json:"generations"`
	BuildMS     float64                    `json:"build_ms"`
	Usage       model.Usage                `json:"provider_usage"`
}

func ValidRetrievalProfile(p string) bool {
	return p == ProfileB1 || p == ProfileB3Contract || p == ProfileB3BGE || p == ProfileB3Voyage || p == ProfileB3Qwen
}

// usageMeter measures only what the adapter reports. Calls include retries when
// the adapter reports them. An unknown/invalid summand makes that field unknown.
type usageMeter struct {
	embed.Embedder
	usage model.Usage
}

func knownZeroUsage() model.Usage {
	var calls, tokens int64
	return model.Usage{Calls: &calls, InputTokens: &tokens}
}

func addUsage(total **int64, term *int64) {
	if *total == nil {
		return
	}
	if term == nil || *term < 0 || **total > math.MaxInt64-*term {
		*total = nil
		return
	}
	n := **total + *term
	*total = &n
}

func (m *usageMeter) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	v, u, err := m.Embedder.Embed(ctx, kind, texts)
	addUsage(&m.usage.Calls, u.Calls)
	addUsage(&m.usage.InputTokens, u.InputTokens)
	return v, u, err
}

func (m *usageMeter) take() model.Usage {
	u := m.usage
	m.usage = knownZeroUsage()
	return u
}

// RunRetrieval builds each corpus once, queries pinned generations, and removes
// every temporary instance. Unlike Run's lifecycle cases, only search cases are
// allowed here; no corpus changes between queries. No answering model is used.
func RunRetrieval(ctx context.Context, suite *Suite, opts RetrievalOptions) Report {
	r := newReport(suite, opts.CodeRevision)
	r.setProfile(opts.Profile)
	r.Manifest.Schema = "minerva-eval-retrieval-v1"
	r.Manifest.Mode = "shared-corpus-retrieval"
	r.Manifest.ProviderDetails = opts.ProviderDetails
	r.Manifest.ChunkManifests = map[string]string{}
	for i, l := range r.Manifest.Limitations {
		if strings.HasPrefix(l, "Latency includes") {
			r.Manifest.Limitations[i] = "Query latency excludes import and index build; RSS and index size are unmeasured."
		}
		if strings.HasPrefix(l, "Coverage records") {
			r.Manifest.Limitations[i] = "indexes.json records the complete canonical chunk manifest verified by every successful generation build."
		}
		if strings.HasPrefix(l, "Only pinned synthetic") {
			r.Manifest.Limitations[i] = "Only pinned synthetic corpora are imported. Real B3 profiles send corpus chunks and queries to the explicitly selected embedding provider; no private databases are read."
		}
		if strings.HasPrefix(l, "B0 emits events") {
			r.Manifest.Limitations[i] = "All shared retrieval profiles emit exact spans with the same item and UTF-8 ref-object byte budgets; this is not a quote-token-matched comparison."
		}
		if strings.HasPrefix(l, "Fake embeddings") {
			r.Manifest.Limitations[i] = "Fake embeddings test contracts only. All retrieval quality metrics remain null. Semantic quality requires a separately selected real embedding profile."
		}
	}
	r.Manifest.Limitations = append(r.Manifest.Limitations,
		"One index per corpus/profile; query latency includes source-byte validation but excludes import and build. Runs are not labeled cold/warm without host measurements.",
		"Positive support requires complete gold byte-range coverage in the emitted spans; partial_support never counts as a hit. Gold text is neither indexed nor copied into reports.",
		"Absent-support probes report empty_response and candidates, not correct absence or answerability. There is no calibrated KNN abstention threshold.")
	r.Cases = make([]Result, len(suite.Cases))
	notified := make([]bool, len(suite.Cases))
	defer func() {
		if opts.Observe != nil {
			for i, c := range r.Cases {
				if !notified[i] {
					opts.Observe(c)
				}
			}
		}
	}()
	for i, c := range suite.Cases {
		r.Cases[i] = Result{CaseID: c.ID, FamilyID: c.Family, Split: c.Split, Kind: c.Kind, Language: c.Language, SourceLanguage: c.SourceLanguage, Category: c.Category, AbsentSupport: c.NoMatch, Outcome: "not_run", Checks: []Check{}, Limitations: []string{}}
	}
	failAll := func(code string) Report {
		for i := range r.Cases {
			r.Cases[i].Outcome = "error"
			r.Cases[i].ErrorCode = code
		}
		return r
	}
	if !ValidRetrievalProfile(opts.Profile) {
		return failAll("unsupported_retrieval_profile")
	}
	strategy := opts.Strategy
	if strategy == "" {
		strategy = model.StrategyHybridRRFV1
	}
	if !strategy.Concrete() {
		return failAll("invalid_search_strategy")
	}
	r.Manifest.Strategy = strategy
	if strategy != model.StrategyHybridRRFV1 && opts.Profile == ProfileB1 {
		return failAll("dense_strategy_requires_vector_profile")
	}
	r.Manifest.Limitations = append(r.Manifest.Limitations, "Query strategy is selected independently from embedding/index profiles. B3 runs build both indexes for comparable build accounting; dense-only disables lexical and exact queries.")
	if strategy == model.StrategyDenseIdentifierPriorityV1 {
		r.Manifest.Limitations = append(r.Manifest.Limitations, "Identifier-priority diagnostics run a dense-only reference on the same query vector and pinned generations. Its separate latency is excluded from primary query latency; provider calls/usage count only the first embedding. Numeric tokens are identifiers; compound spelling/adjacency is not guaranteed.")
	}
	for _, c := range suite.Cases {
		if c.Kind != "search" {
			return failAll("retrieval_requires_search_cases")
		}
		for _, set := range c.Supports {
			for _, key := range set {
				if key.Span == nil {
					return failAll("exact_support_spans_required")
				}
			}
		}
	}
	real := opts.Profile == ProfileB3BGE || opts.Profile == ProfileB3Voyage || opts.Profile == ProfileB3Qwen
	if real && opts.Embedder == nil {
		return failAll("embedder_required")
	}
	if real {
		for _, c := range suite.Cases {
			if !model.ValidSHA256Hex(opts.ExpectedManifests[c.Corpus]) {
				return failAll("expected_manifest_required")
			}
		}
	}
	base := opts.Embedder
	if opts.Profile == ProfileB1 && base != nil {
		return failAll("lexical_profile_cannot_embed")
	}
	if opts.Profile == ProfileB3Contract {
		if base != nil {
			return failAll("contract_profile_uses_fixed_fake")
		}
		base = fake.New()
	}
	var meter *usageMeter
	if base != nil {
		profile := base.Profile()
		if profile.Validate() != nil || (real && profile.Provider == "fake") {
			return failAll("invalid_embedding_profile")
		}
		profile.ID = model.EmbeddingProfileID(profile)
		r.Manifest.Embedding = &profile
		meter = &usageMeter{Embedder: base, usage: knownZeroUsage()}
	}
	var rm *rerankMeter
	var sp *model.SearchProfile
	if rerankStrategy(strategy) {
		rr := opts.Reranker
		if opts.Profile == ProfileB3Contract && rr == nil {
			rr = rrfake.New()
		}
		if rr == nil || base == nil {
			return failAll("reranker_required")
		}
		rp := rr.Profile()
		if rp.Validate() != nil || (real && rp.Provider == "fake") || (opts.Profile == ProfileB3Contract && rp.Provider != "fake") {
			return failAll("invalid_reranker_profile")
		}
		rp.ID = model.RerankerProfileID(rp)
		p := CandidateSearchProfile(base.Profile(), rp, strategy)
		if opts.SearchProfile != nil {
			p = *opts.SearchProfile
		} else if real {
			return failAll("search_profile_required")
		}
		if p.CandidatePolicy != string(strategy) || retrieval.ValidateRerankBinding(base, rr, p) != nil {
			return failAll("invalid_search_profile")
		}
		p.ID = model.SearchProfileID(p)
		sp = &p
		r.Manifest.Reranker, r.Manifest.SearchProfile = &rp, &p
		rm = &rerankMeter{Reranker: rr, usage: knownZeroRerankUsage()}
		r.Manifest.Limitations = append(r.Manifest.Limitations, "Selected reranker receives canonical authorized candidate text and the query; any selected route failure yields no hits. Candidate support uses the submitted pool before output budget, with no source metadata or gold supplied to either model.")
	} else if opts.Reranker != nil || opts.SearchProfile != nil {
		return failAll("unselected_reranker_configuration")
	}
	for _, spec := range suite.Manifest.Corpora {
		var indices []int
		for i, c := range suite.Cases {
			if c.Corpus == spec.ID {
				indices = append(indices, i)
			}
		}
		if len(indices) == 0 {
			continue
		}
		setError := func(code string) {
			for _, i := range indices {
				r.Cases[i].Outcome = "error"
				r.Cases[i].ErrorCode = code
			}
		}
		if ctx.Err() != nil {
			for _, i := range indices {
				r.Cases[i].ErrorCode = "cancelled"
			}
			continue
		}
		var emb embed.Embedder
		if meter != nil {
			emb = meter
		}
		var memo *queryMemo
		if strategy == model.StrategyDenseIdentifierPriorityV1 && emb != nil {
			memo = &queryMemo{Embedder: emb}
			emb = memo
		}
		var rr rerank.Reranker
		if rm != nil {
			rr = rm
		}
		e, err := newEnvironmentWithReranker(ctx, opts.Profile, emb, rr, sp)
		if err != nil {
			setError("store_open")
			continue
		}
		e.sharedRetrieval = true
		e.strategy = strategy
		corpus := suite.Corpora[spec.ID]
		var index CorpusIndex
		if err = e.importCorpus(ctx, corpus); err == nil {
			index, err = prepareRetrieval(ctx, e, corpus, opts.ExpectedManifests[spec.ID])
		}
		if meter != nil {
			index.Usage = meter.take()
		} else {
			index.Usage = knownZeroUsage()
		}
		if err != nil {
			index.CorpusID = spec.ID
			index.ErrorCode = "retrieval_setup"
			index.ErrorReason = retrieval.BuildFailureReason(err)
			setError("retrieval_setup")
			if ctx.Err() != nil {
				setError("cancelled")
			}
		} else {
			r.Manifest.ChunkManifests[spec.ID] = index.Manifest.SHA256
			for _, i := range indices {
				c := suite.Cases[i]
				result := &r.Cases[i]
				if ctx.Err() != nil {
					result.ErrorCode = "cancelled"
					continue
				}
				start := time.Now()
				if memo != nil {
					memo.reset()
				}
				result.Outcome = "passed"
				e.candidates = nil
				err := measureSearch(ctx, e, corpus, c, suite.Manifest.Limit, result)
				result.ElapsedMS = float64(time.Since(start).Microseconds()) / 1000
				if err == nil {
					err = measureRankMetrics(ctx, e, corpus, c, suite.Manifest.Limit, result)
				}
				if rm != nil {
					result.RerankDiagnostic = rm.take()
					result.RerankDiagnostic.Candidates = len(e.candidates)
					if err == nil {
						err = measureCandidateSupport(ctx, e, corpus, c, result.RerankDiagnostic)
					}
				}
				if err == nil && strategy == model.StrategyDenseIdentifierPriorityV1 {
					err = measurePriorityDiagnostic(ctx, e, corpus, c, suite.Manifest.Limit, result)
				}
				if meter != nil {
					u := meter.take()
					result.ProviderUsage = &u
				}
				if err != nil {
					result.Outcome = "error"
					result.ErrorCode = err.Error()
				}
				if ctx.Err() != nil {
					result.Outcome = "error"
					result.ErrorCode = "cancelled"
				}
				if result.Outcome == "passed" || result.Outcome == "measured" {
					for _, check := range result.Checks {
						if !check.Pass {
							result.Outcome = "failed"
						}
					}
				}
				if c.NoMatch {
					result.Metrics.CorrectAbsence = nil
					if result.Evidence != nil {
						empty := len(result.Evidence.Hits) == 0
						result.EmptyResponse = &empty
					}
				}
				if opts.Observe != nil {
					opts.Observe(*result)
					notified[i] = true
				}
			}
		}
		r.Indexes = append(r.Indexes, index)
		if e.close() != nil {
			setError("temp_cleanup")
		}
	}
	total := knownZeroUsage()
	for _, index := range r.Indexes {
		addUsage(&total.Calls, index.Usage.Calls)
		addUsage(&total.InputTokens, index.Usage.InputTokens)
	}
	for _, c := range r.Cases {
		if c.ProviderUsage != nil {
			addUsage(&total.Calls, c.ProviderUsage.Calls)
			addUsage(&total.InputTokens, c.ProviderUsage.InputTokens)
		}
	}
	r.Manifest.ProviderUsage = total
	if rm != nil {
		total := knownZeroRerankUsage()
		for _, c := range r.Cases {
			if c.RerankDiagnostic != nil {
				addRerankUsage(&total, c.RerankDiagnostic.Usage)
			}
		}
		r.Manifest.RerankUsage = &total
	}
	return r
}

func prepareRetrieval(ctx context.Context, e *environment, c Corpus, expected string) (index CorpusIndex, err error) {
	index = CorpusIndex{CorpusID: c.Spec.ID, Generations: []model.GenerationManifest{}}
	start := time.Now()
	defer func() { index.BuildMS = float64(time.Since(start).Microseconds()) / 1000 }()
	plan, err := e.service.PlanEvidenceIndex(ctx, owner, c.Spec.Space, model.ProjectionProfile{})
	if err != nil {
		return index, err
	}
	index.Manifest = plan
	if err = plan.Validate(); err != nil {
		return index, err
	}
	if expected != "" && plan.SHA256 != expected {
		return index, errors.New("manifest_mismatch")
	}
	kinds := []model.GenerationKind{model.GenerationLexical}
	if e.profile != ProfileB1 {
		kinds = append(kinds, model.GenerationVector)
	}
	for _, kind := range kinds {
		gen, err := e.service.BuildEvidenceIndex(ctx, owner, model.BuildRequest{SpaceID: c.Spec.Space, Kind: kind, Projection: plan.Projection, ExpectedManifestSHA256: plan.SHA256})
		if err != nil {
			return index, err
		}
		if gen.State != model.GenerationReady || gen.Documents == nil || *gen.Documents != plan.Chunks {
			return index, errors.New("incomplete_generation")
		}
		if kind == model.GenerationVector && (gen.Vectors == nil || *gen.Vectors != *gen.Documents) {
			return index, errors.New("incomplete_vectors")
		}
		e.active[kind] = gen.ID
		index.Generations = append(index.Generations, gen)
	}
	return index, nil
}
