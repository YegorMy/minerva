package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// ProjectionParams are the typed knobs of a projection. Sizes are in bytes of UTF-8 source text.
type ProjectionParams struct {
	MaxChunkBytes   int  `json:"max_chunk_bytes"`
	OverlapBytes    int  `json:"overlap_bytes"`
	KeepIdentifiers bool `json:"keep_identifiers"`
	KeepNegation    bool `json:"keep_negation"`
}

// ProjectionProfile fixes how source text becomes searchable text. Its ID is the hex
// SHA-256 of the encoding/json form of the struct with ID set to "" (content-addressed).
type ProjectionProfile struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Version    string           `json:"version"`
	Tokenizer  string           `json:"tokenizer"`
	Normalizer string           `json:"normalizer"`
	Stemmers   []string         `json:"stemmers"`
	Chunker    string           `json:"chunker"`
	Params     ProjectionParams `json:"params"`
}

// EmbeddingProfile fixes how a dense embedding space is produced. Content-addressed like ProjectionProfile.
type EmbeddingProfile struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	ModelRevision string `json:"model_revision"`
	Dimensions    int    `json:"dimensions"`
	Metric        string `json:"metric"` // cosine|dot|l2
	Normalized    bool   `json:"normalized"`
	QueryPrep     string `json:"query_prep"`
	DocumentPrep  string `json:"document_prep"`
	Tokenizer     string `json:"tokenizer"`
	MaxTokens     int    `json:"max_tokens"`
}

func hashJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil { // plain typed structs cannot fail to marshal
		panic("model: profile marshal: " + err.Error())
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// ProjectionProfileID returns the content-addressed ID of p, ignoring p.ID. The canonical
// form is encoding/json of the typed struct in declared field order, with ID "" and a nil
// Stemmers slice encoded as an empty list.
func ProjectionProfileID(p ProjectionProfile) string {
	p.ID = ""
	if p.Stemmers == nil {
		p.Stemmers = []string{}
	}
	return hashJSON(p)
}

// EmbeddingProfileID returns the content-addressed ID of p, ignoring p.ID. The canonical
// form is encoding/json of the typed struct in declared field order with ID "".
func EmbeddingProfileID(p EmbeddingProfile) string {
	p.ID = ""
	return hashJSON(p)
}

func anyEmpty(vals ...string) bool {
	for _, v := range vals {
		if v == "" {
			return true
		}
	}
	return false
}

// Validate checks required fields and that a non-empty ID equals ProjectionProfileID.
func (p ProjectionProfile) Validate() error {
	if anyEmpty(p.Name, p.Version, p.Tokenizer, p.Normalizer, p.Chunker) {
		return fmt.Errorf("projection profile: empty name, version, tokenizer, normalizer or chunker: %w", ErrInvalid)
	}
	if p.Params.MaxChunkBytes <= 0 || p.Params.OverlapBytes < 0 || p.Params.OverlapBytes >= p.Params.MaxChunkBytes {
		return fmt.Errorf("projection profile: bad chunk bytes or overlap: %w", ErrInvalid)
	}
	if p.ID != "" && p.ID != ProjectionProfileID(p) {
		return fmt.Errorf("projection profile: id mismatch: %w", ErrInvalid)
	}
	return nil
}

// Validate checks required fields and that a non-empty ID equals EmbeddingProfileID.
func (p EmbeddingProfile) Validate() error {
	if anyEmpty(p.Provider, p.Model, p.ModelRevision, p.Tokenizer) {
		return fmt.Errorf("embedding profile: empty provider, model, revision or tokenizer: %w", ErrInvalid)
	}
	if p.Dimensions <= 0 || p.MaxTokens <= 0 {
		return fmt.Errorf("embedding profile: dimensions and max_tokens must be positive: %w", ErrInvalid)
	}
	switch p.Metric {
	case "cosine", "dot", "l2":
	default:
		return fmt.Errorf("embedding profile: unknown metric: %w", ErrInvalid)
	}
	if p.ID != "" && p.ID != EmbeddingProfileID(p) {
		return fmt.Errorf("embedding profile: id mismatch: %w", ErrInvalid)
	}
	return nil
}

// Usage reports embedder consumption. A nil field means unknown, never zero.
// JSON: nil fields are omitted.
type Usage struct {
	Calls       *int64 `json:"calls,omitempty"`
	InputTokens *int64 `json:"input_tokens,omitempty"`
}

// IndexDocument is one searchable unit derived from exactly one span inside one text part (M0b).
// LexicalText is the normalized projection used only for lexical matching and is never a quote;
// quotes come from the source spans via OpenSpan. The dense embedder input is the original
// span text (with the profile's DocumentPrep), not LexicalText.
type IndexDocument struct {
	ID          string    `json:"id"`
	SourceSpans []SpanRef `json:"source_spans"`
	// Memory is the belief target of a belief document; exactly one of SourceSpans and Memory
	// is set. For Memory, SourceSHA256 is the SHA-256 of that revision's Statement.
	Memory *MemoryRef `json:"memory,omitempty"`
	// Roots are the evidence roots of a belief document. They are not a document quote:
	// citations of a belief come only from Evidence(ref).
	Roots               []EvidenceRef `json:"roots,omitempty"`
	ProjectionProfileID string        `json:"projection_profile_id"`
	LexicalText         string        `json:"lexical_text"`
	LexicalSHA256       string        `json:"lexical_sha256"`
	SourceSHA256        string        `json:"source_sha256"`
}

// Validate checks the target shape: exactly one of non-empty SourceSpans and Memory, Roots
// only with Memory, and a Memory target is a belief. It does not check the ID or hashes.
func (d IndexDocument) Validate() error {
	hasSpans := len(d.SourceSpans) > 0
	if hasSpans == (d.Memory != nil) {
		return fmt.Errorf("index document needs exactly one target, source spans or memory: %w", ErrInvalid)
	}
	if d.Memory == nil {
		if len(d.Roots) > 0 {
			return fmt.Errorf("index document: roots are only valid with a memory target: %w", ErrInvalid)
		}
		return nil
	}
	if d.Memory.Kind != RefBelief {
		return fmt.Errorf("index document: memory target must be a belief: %w", ErrInvalid)
	}
	if err := d.Memory.Validate(); err != nil {
		return err
	}
	for _, r := range d.Roots {
		if err := r.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// IndexDocumentID is the content-addressed ID of d: hex SHA-256 of the encoding/json form of
// {projection_profile_id, source_spans, lexical_sha256, source_sha256} plus, only when set,
// memory and roots (omitempty, so the ID of every source-only document is unchanged). The
// document ID and LexicalText do not participate; nil spans encode as an empty list.
func IndexDocumentID(d IndexDocument) string {
	spans := d.SourceSpans
	if spans == nil {
		spans = []SpanRef{}
	}
	return hashJSON(struct {
		ProjectionProfileID string        `json:"projection_profile_id"`
		SourceSpans         []SpanRef     `json:"source_spans"`
		LexicalSHA256       string        `json:"lexical_sha256"`
		SourceSHA256        string        `json:"source_sha256"`
		Memory              *MemoryRef    `json:"memory,omitempty"`
		Roots               []EvidenceRef `json:"roots,omitempty"`
	}{d.ProjectionProfileID, spans, d.LexicalSHA256, d.SourceSHA256, d.Memory, d.Roots})
}

type GenerationKind string

const (
	GenerationLexical GenerationKind = "lexical"
	GenerationVector  GenerationKind = "vector"
	// Belief kinds index memory targets, never source spans; the two families are not mixed
	// in one generation. IndexStore stores them and returns hits with DocHit.Memory.
	GenerationBeliefLexical GenerationKind = "belief_lexical"
	GenerationBeliefVector  GenerationKind = "belief_vector"
)

const (
	GenerationBuilding = "building"
	GenerationReady    = "ready"
	GenerationFailed   = "failed"
	GenerationRetired  = "retired"
)

// GenerationManifest describes one immutable-once-ready index generation of a space.
// Documents and Vectors are nil while unknown.
type GenerationManifest struct {
	ManifestSHA256       string `json:"manifest_sha256,omitempty"`
	EmbeddingInputPolicy string `json:"embedding_input_policy,omitempty"`
	// Per-build receipt. Unchanged references the existing active generation;
	// ReusedVectors counts vectors copied into a newly published generation.
	Incremental         bool           `json:"incremental,omitempty"`
	Unchanged           bool           `json:"unchanged,omitempty"`
	ReusedVectors       int64          `json:"reused_vectors,omitempty"`
	ID                  string         `json:"id"`
	SpaceID             string         `json:"space_id"`
	Kind                GenerationKind `json:"kind"`
	State               string         `json:"state"` // building|ready|failed|retired
	ProjectionProfileID string         `json:"projection_profile_id"`
	EmbeddingProfileID  string         `json:"embedding_profile_id,omitempty"`
	CorpusWatermark     int64          `json:"corpus_watermark"`
	ControlWatermark    int64          `json:"control_watermark"`
	MemoryWatermark     int64          `json:"memory_watermark"`
	Documents           *int64         `json:"documents,omitempty"`
	Vectors             *int64         `json:"vectors,omitempty"`
	FailReason          string         `json:"fail_reason,omitempty"`
	CreatedAt           time.Time      `json:"created_at"`
	ReadyAt             *time.Time     `json:"ready_at,omitempty"`
}

// Seal is the builder's claim of completeness, verified by storage at publish.
type Seal struct {
	RetainSpare          bool   `json:"retain_spare,omitempty"`
	ManifestSHA256       string `json:"manifest_sha256,omitempty"`
	EmbeddingInputPolicy string `json:"embedding_input_policy,omitempty"`
	ScanComplete         bool   `json:"scan_complete"`
	Documents            int64  `json:"documents"`
	Vectors              int64  `json:"vectors"`

	ManifestBuckets []ManifestBucket `json:"-"` // Recomputed ranges of this physical evidence copy.
}

type SourceCursor struct {
	AfterChange  int64  `json:"after_change,omitempty"` // journal scan order; zero for canonical scans
	AfterEventID string `json:"after_event_id"`
}

type ScanLimits struct {
	MaxItems int   `json:"max_items"`
	MaxBytes int64 `json:"max_bytes"`
}

// SourcePart is the current revision of one event. Oversized items carry no Parts.
type SourcePart struct {
	Ref            EventRef `json:"ref"`
	Parts          []Part   `json:"parts,omitempty"`
	ConversationID string   `json:"conversation_id"`
	SpaceID        string   `json:"space_id"`
	Role           string   `json:"role"`
	Oversized      bool     `json:"oversized,omitempty"`
}

// SourceBatch is read in one short transaction together with both watermarks. Next is nil at the end.
type SourceBatch struct {
	Items            []SourcePart  `json:"items"`
	Next             *SourceCursor `json:"next,omitempty"`
	CorpusWatermark  int64         `json:"corpus_watermark"`
	ControlWatermark int64         `json:"control_watermark"`
}

// DocHit is a retrieval hit without text.
//
// Exactly one of Spans and Memory is set. A source document hit carries Spans. A belief
// document hit carries Memory, the exact belief revision that was indexed. The evidence roots
// of a belief are never placed in Spans: they are not a document quote.
type DocHit struct {
	DocID  string     `json:"doc_id"`
	Rank   int        `json:"rank"`
	Spans  []SpanRef  `json:"spans"`
	Memory *MemoryRef `json:"memory,omitempty"`
}

// QueryPage is a top-k result from one generation. Exhausted means fewer than k exist.
type QueryPage struct {
	Hits      []DocHit `json:"hits"`
	Exhausted bool     `json:"exhausted"`
	Examined  int      `json:"examined"`
}

// SearchStrategy selects how SearchEvidence combines retrieval routes.
type SearchStrategy string

const (
	// StrategyAutoV1 is the default for an empty request strategy. The engine resolves it per
	// request to a concrete strategy: StrategyHybridRRFV1 when the space has no active vector
	// generation and the request pins no VectorGeneration; otherwise StrategyDenseOnlyV1. It never
	// falls back to lexical because of a missing pinned vector generation, an incompatible
	// embedder or a provider failure. SearchCoverage.Strategy reports the concrete strategy, never auto.
	StrategyAutoV1 SearchStrategy = "auto-v1"
	// StrategyHybridRRFV1 fuses exact, lexical and vector routes with reciprocal-rank fusion v1 (k=60).
	StrategyHybridRRFV1 SearchStrategy = "hybrid-rrf-v1"
	// StrategyDenseOnlyV1 ranks by the vector route alone; exact and lexical routes are not run.
	StrategyDenseOnlyV1 SearchStrategy = "dense-only-v1"
	// StrategyDenseIdentifierPriorityV1 ranks by the vector route and may promote at most one
	// span ahead of the dense order: a lexical candidate whose exact span contains every distinct
	// identifier token of the query (as classified by the pinned projection). Queries without
	// identifiers rank exactly as StrategyDenseOnlyV1.
	StrategyDenseIdentifierPriorityV1 SearchStrategy = "dense-identifier-priority-v1"
	// StrategyRerankV1 ranks by a reranker over a bounded candidate pool: dense top-K union
	// lexical top-K, deduplicated by exact span, at most SearchProfile.MaxPairs candidates (agreed
	// 50+50, max 100). Both routes and the reranker are mandatory. The current revision, tombstone
	// and policy checks and the permitted canonical text read happen BEFORE any text is sent to the
	// reranker and are repeated before hits are emitted. Order is score descending, ties broken by
	// canonical span key; then the existing current filter and the utf8-bytes@1 prefix budget apply.
	// A missing route or reranker yields route_unavailable; a provider or protocol error or an
	// oversized pair yields route_failed. Both return empty hits and never fall back to another ordering.
	StrategyRerankV1 SearchStrategy = "rerank-v1"
	// StrategyDenseRerankV1 is StrategyRerankV1 with the dense top-K candidates only (ablation);
	// the lexical route is not run. Same ordering, failure and no-fallback rules.
	StrategyDenseRerankV1 SearchStrategy = "dense-rerank-v1"
)

// RouteDetailNotSelected marks a route the selected strategy does not run.
const RouteDetailNotSelected = "not_selected_by_strategy"

// RouteStatusDisabled is RouteStatus.Status for a route the strategy does not run.
const RouteStatusDisabled = "disabled"

// EffectiveStrategy validates s and resolves only the empty alias: empty returns StrategyAutoV1
// and every known strategy (auto and concrete) returns itself. Unknown values return an error
// wrapping ErrInvalid; callers must check before any route or provider call. Turning
// StrategyAutoV1 into a concrete strategy is the engine's job.
func EffectiveStrategy(s SearchStrategy) (SearchStrategy, error) {
	switch s {
	case "":
		return StrategyAutoV1, nil
	case StrategyAutoV1, StrategyHybridRRFV1, StrategyDenseOnlyV1, StrategyDenseIdentifierPriorityV1, StrategyRerankV1, StrategyDenseRerankV1:
		return s, nil
	}
	return "", fmt.Errorf("unknown search strategy: %w", ErrInvalid)
}

// Concrete reports whether s runs as-is. It is false for StrategyAutoV1 and unknown values.
// SearchCoverage.Strategy must always be Concrete.
func (s SearchStrategy) Concrete() bool {
	switch s {
	case StrategyHybridRRFV1, StrategyDenseOnlyV1, StrategyDenseIdentifierPriorityV1, StrategyRerankV1, StrategyDenseRerankV1:
		return true
	}
	return false
}

// SearchEvidenceRequest searches one space. Empty generation IDs mean the active ones.
type SearchEvidenceRequest struct {
	SpaceID           string `json:"space_id"`
	Query             string `json:"query"`
	Provider          string `json:"provider,omitempty"`
	Role              string `json:"role,omitempty"`
	LexicalGeneration string `json:"lexical_generation,omitempty"`
	VectorGeneration  string `json:"vector_generation,omitempty"`
	MaxItems          int    `json:"max_items"`
	MaxTokens         int    `json:"max_tokens"`
	Continuation      string `json:"continuation,omitempty"`
	// Scope restricts dense or reranked evidence candidates before top-k. It requires a source anchor.
	Scope *SourceScope `json:"scope,omitempty"`
	// Strategy selects the retrieval strategy; empty means StrategyAutoV1 (see EffectiveStrategy).
	Strategy SearchStrategy `json:"strategy,omitempty"`
	// AutoContextID is set only by automatic quote hints: candidates are limited, before each branch's
	// top-k, to what the owner area may quote. It needs StrategyRerankV1 and no Scope.
	AutoContextID string `json:"auto_context_id,omitempty"`
}

// RouteStatus is the state of one retrieval route; Status is ok|failed|unavailable|partial|lagging|disabled.
type RouteStatus struct {
	Name             string `json:"name"`
	Status           string `json:"status"`
	Detail           string `json:"detail,omitempty"`
	GenerationID     string `json:"generation_id,omitempty"`
	ProfileID        string `json:"profile_id,omitempty"`
	CorpusWatermark  int64  `json:"corpus_watermark"`
	ControlWatermark int64  `json:"control_watermark"`
	// MemoryWatermark is the memory watermark a belief route observed; omitted (0) for
	// source routes, so the JSON of every existing source route is unchanged.
	MemoryWatermark int64 `json:"memory_watermark,omitempty"`
}

type AppliedLimits struct {
	MaxItems      int    `json:"max_items"`
	MaxTokens     int    `json:"max_tokens"`
	ItemsEmitted  int    `json:"items_emitted"`
	TokensEmitted int    `json:"tokens_emitted"`
	Tokenizer     string `json:"tokenizer,omitempty"`
}

// LayerCoverage describes one evidence layer; Pending nil means unknown.
type LayerCoverage struct {
	Layer       string   `json:"layer"`
	Status      string   `json:"status"`
	Pending     *int     `json:"pending,omitempty"`
	Unit        string   `json:"unit,omitempty"`
	Limitations []string `json:"limitations,omitempty"`
}

// SearchCoverage reports what a search covered and why it stopped.
type SearchCoverage struct {
	Snapshot string `json:"snapshot"`
	// Strategy is the effective strategy the search ran. The engine always sets it, and it
	// participates in the snapshot.
	Strategy         SearchStrategy  `json:"strategy"`
	Routes           []RouteStatus   `json:"routes"`
	Layers           []LayerCoverage `json:"layers"`
	Truncated        bool            `json:"truncated"`
	TruncationReason string          `json:"truncation_reason,omitempty"`
	Continuation     string          `json:"continuation,omitempty"`
	NoContinuation   string          `json:"no_continuation,omitempty"`
	// SearchProfileID is the SearchProfile used, when the strategy needs one.
	SearchProfileID string `json:"search_profile_id,omitempty"`
	// Rerank reports the reranking stage; nil when the strategy does not rerank.
	Rerank *RerankCoverage `json:"rerank,omitempty"`
}

// EvidenceHit carries no text: quotes are obtained through OpenSpan.
type EvidenceHit struct {
	Score  *float64  `json:"score,omitempty"` // Present only for reranked hits, including a real zero.
	Spans  []SpanRef `json:"spans"`
	Routes []string  `json:"routes"`
	Rank   int       `json:"rank"`
}

type SearchEvidenceResult struct {
	Status   string         `json:"status"` // matches|no_matches_in_searched_slice|...
	Hits     []EvidenceHit  `json:"hits"`
	Limits   AppliedLimits  `json:"limits"`
	Coverage SearchCoverage `json:"coverage"`
}

// BuildRequest asks to build a generation. ExpectedActive is the active generation ID
// the publish must replace ("" when none).
type BuildRequest struct {
	// WarmCopy requests another physical copy of the current evidence index for
	// incremental rotation. Ordinary builds can reuse the current generation.
	WarmCopy       bool              `json:"warm_copy,omitempty"`
	Incremental    bool              `json:"incremental,omitempty"`
	SpaceID        string            `json:"space_id"`
	Kind           GenerationKind    `json:"kind"`
	Projection     ProjectionProfile `json:"projection"`
	ExpectedActive string            `json:"expected_active,omitempty"`
	// ExpectedManifestSHA256 is the v3 ChunkManifestSummary.SHA256 the build must reproduce; it must be
	// lowercase 64-hex (see ValidSHA256Hex) and is validated before side effects. Empty
	// accepts the current manifest. A matching verified receipt can satisfy the pin when the
	// generation is current. A changed build reproduces the digest before publication.
	ExpectedManifestSHA256 string `json:"expected_manifest_sha256,omitempty"`
}
