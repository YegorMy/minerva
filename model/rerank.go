package model

import (
	"encoding/hex"
	"fmt"
)

// Reranker score conventions. Scores of different reranker profiles are never comparable,
// and scores must never be mixed with retrieval scores or thresholded across profiles.
const (
	ScoreProbability       = "probability"
	ScoreLogit             = "logit"
	ScoreProviderRelevance = "provider-relevance"
)

// TruncationReject is the only valid TruncationPolicy in v1: a pair that may exceed the
// bound is an error before any call; text is never silently truncated.
const TruncationReject = "reject"

// RerankerProfile fixes how a reranker scores (query, document) pairs. Content-addressed like
// EmbeddingProfile. An unproven profile (empty PairBound) is not usable.
type RerankerProfile struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	ModelRevision string `json:"model_revision"`
	// Tokenizer and TokenizerRevision identify the tokenizer used for the pair bound.
	Tokenizer         string `json:"tokenizer"`
	TokenizerRevision string `json:"tokenizer_revision"`
	// MaxPairTokens is the effective per-pair limit of model+tokenizer as audited.
	MaxPairTokens int `json:"max_pair_tokens"`
	// PairBound is the versioned identifier of the PROVEN upper-bound method for
	// query+document+framing tokens against MaxPairTokens (e.g. "bge-xlmr-bytes+specials/1").
	PairBound string `json:"pair_bound"`
	// Framing identifies the instruction/template/special-token framing; "" only when the
	// provider applies none.
	Framing string `json:"framing"`
	// Instruction is the instruction text for instruction-following rerankers; "" when unused.
	Instruction string `json:"instruction"`
	// ScoreConvention is probability|logit|provider-relevance.
	ScoreConvention  string `json:"score_convention"`
	TruncationPolicy string `json:"truncation_policy"` // only "reject" in v1
	AdapterVersion   string `json:"adapter_version"`
}

// RerankerProfileID returns the content-addressed ID of p, ignoring p.ID. The canonical form
// is encoding/json of the typed struct in declared field order with ID "".
func RerankerProfileID(p RerankerProfile) string {
	p.ID = ""
	return hashJSON(p)
}

// Validate checks required fields, enums, the positive limit, and that a non-empty ID equals
// RerankerProfileID. Errors wrap ErrInvalid.
func (p RerankerProfile) Validate() error {
	if anyEmpty(p.Provider, p.Model, p.ModelRevision, p.Tokenizer, p.TokenizerRevision, p.PairBound, p.AdapterVersion) {
		return fmt.Errorf("reranker profile: empty provider, model, revision, tokenizer, tokenizer revision, pair bound or adapter version: %w", ErrInvalid)
	}
	if p.MaxPairTokens <= 0 {
		return fmt.Errorf("reranker profile: max_pair_tokens must be positive: %w", ErrInvalid)
	}
	switch p.ScoreConvention {
	case ScoreProbability, ScoreLogit, ScoreProviderRelevance:
	default:
		return fmt.Errorf("reranker profile: unknown score convention: %w", ErrInvalid)
	}
	if p.TruncationPolicy != TruncationReject {
		return fmt.Errorf("reranker profile: truncation policy must be %q: %w", TruncationReject, ErrInvalid)
	}
	if p.ID != "" && p.ID != RerankerProfileID(p) {
		return fmt.Errorf("reranker profile: id mismatch: %w", ErrInvalid)
	}
	return nil
}

// MaxSearchPairs is the hard upper bound for SearchProfile.MaxPairs.
const MaxSearchPairs = 1000

// SearchProfile fixes the candidate and reranking parameters of a search. Content-addressed;
// its digest participates in the search snapshot identity (the engine's job).
type SearchProfile struct {
	ID                 string `json:"id"`
	EmbeddingProfileID string `json:"embedding_profile_id"`
	// RerankerProfileID is "" for no reranker, else a 64-hex RerankerProfileID.
	RerankerProfileID string `json:"reranker_profile_id"`
	// CandidatePolicy names the candidate-pool policy (e.g. "rerank-v1"); required when a
	// reranker is set, empty otherwise.
	CandidatePolicy string `json:"candidate_policy"`
	DenseTopK       int    `json:"dense_top_k"`
	LexicalTopK     int    `json:"lexical_top_k"`
	MaxPairs        int    `json:"max_pairs"`
}

// SearchProfileID returns the content-addressed ID of p, ignoring p.ID.
func SearchProfileID(p SearchProfile) string {
	p.ID = ""
	return hashJSON(p)
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && s == hex.EncodeToString(b) // lowercase only
}

// Validate checks the profile rules and that a non-empty ID equals SearchProfileID.
func (p SearchProfile) Validate() error {
	if !isHex64(p.EmbeddingProfileID) {
		return fmt.Errorf("search profile: embedding profile id must be 64 lowercase hex: %w", ErrInvalid)
	}
	if p.DenseTopK < 0 || p.LexicalTopK < 0 || p.MaxPairs < 0 {
		return fmt.Errorf("search profile: negative limit: %w", ErrInvalid)
	}
	if p.RerankerProfileID == "" {
		if p.CandidatePolicy != "" {
			return fmt.Errorf("search profile: candidate policy without reranker: %w", ErrInvalid)
		}
	} else {
		if !isHex64(p.RerankerProfileID) {
			return fmt.Errorf("search profile: reranker profile id must be 64 lowercase hex: %w", ErrInvalid)
		}
		if p.CandidatePolicy == "" {
			return fmt.Errorf("search profile: reranker requires candidate policy: %w", ErrInvalid)
		}
		if p.MaxPairs <= 0 || p.MaxPairs > MaxSearchPairs || p.MaxPairs < p.DenseTopK || p.MaxPairs < p.LexicalTopK {
			return fmt.Errorf("search profile: max_pairs must be in (0,%d] and >= each top-k: %w", MaxSearchPairs, ErrInvalid)
		}
	}
	if p.ID != "" && p.ID != SearchProfileID(p) {
		return fmt.Errorf("search profile: id mismatch: %w", ErrInvalid)
	}
	return nil
}

// RerankCoverage statuses.
const (
	RerankOK          = "ok"
	RerankUnavailable = "unavailable"
	RerankFailed      = "failed"
	RerankNotSelected = "not_selected"
)

// RerankCoverage reports the reranking stage of a search. It carries counts only, never text.
type RerankCoverage struct {
	ProfileID string `json:"profile_id,omitempty"`
	Status    string `json:"status"` // ok|unavailable|failed|not_selected
	// Detail is a bounded diagnostic without any document or query text.
	Detail           string `json:"detail,omitempty"`
	PoolCap          int    `json:"pool_cap"`
	CandidatesPooled int    `json:"candidates_pooled"`
	CandidatesSent   int    `json:"candidates_sent"`
	DroppedStale     int    `json:"dropped_stale"`
	DroppedDenied    int    `json:"dropped_denied"`
	DroppedDeleted   int    `json:"dropped_deleted"`
	Usage            Usage  `json:"usage"`
}

// MaxRerankDetailBytes bounds RerankCoverage.Detail.
const MaxRerankDetailBytes = 256

// Validate checks the status enum, non-negative counts, CandidatesSent <= CandidatesPooled <=
// PoolCap, and the Detail bound.
func (c RerankCoverage) Validate() error {
	switch c.Status {
	case RerankOK, RerankUnavailable, RerankFailed, RerankNotSelected:
	default:
		return fmt.Errorf("rerank coverage: unknown status: %w", ErrInvalid)
	}
	if c.PoolCap < 0 || c.CandidatesPooled < 0 || c.CandidatesSent < 0 || c.DroppedStale < 0 || c.DroppedDenied < 0 || c.DroppedDeleted < 0 {
		return fmt.Errorf("rerank coverage: negative count: %w", ErrInvalid)
	}
	if c.CandidatesSent > c.CandidatesPooled || c.CandidatesPooled > c.PoolCap {
		return fmt.Errorf("rerank coverage: need sent <= pooled <= pool cap: %w", ErrInvalid)
	}
	if len(c.Detail) > MaxRerankDetailBytes {
		return fmt.Errorf("rerank coverage: detail too long: %w", ErrInvalid)
	}
	return nil
}
