package model

import (
	"encoding/hex"
	"fmt"
	"unicode/utf8"
)

// Reranker score conventions. Scores of different reranker profiles are never comparable,
// and scores must never be mixed with retrieval scores or thresholded across profiles.
const (
	ScoreProbability       = "probability"
	ScoreLogit             = "logit"
	ScoreProviderRelevance = "provider-relevance"
)

// TruncationReject is the only valid TruncationPolicy in v1: no truncated or unverified pair
// score is ever returned as success. Depending on PairBound the check happens before the call
// (an a-priori bound) or after it (a verified-usage method that may cost extra requests and may
// refuse a pair that was not actually truncated); either way the pair is an error, never a
// silently truncated score.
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
	// PairBound is the versioned identifier of the PROVEN method that establishes no pair was
	// truncated at MaxPairTokens, including framing tokens. It may be an a-priori bound checked
	// before the call or a post-call verification pinned to an audited server, tokenizer and
	// framing (e.g. "omlx-0.7.2-usage-sum-below-max-length/1"); a post-call method is never
	// presented as an a-priori bound.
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
	// UTF-8 is checked before hashing: encoding/json replaces invalid bytes with U+FFFD, so
	// distinct invalid profiles would otherwise share an ID.
	if !allUTF8(p.ID, p.Provider, p.Model, p.ModelRevision, p.Tokenizer, p.TokenizerRevision, p.PairBound, p.Framing, p.Instruction, p.ScoreConvention, p.TruncationPolicy, p.AdapterVersion) {
		return fmt.Errorf("reranker profile: invalid UTF-8: %w", ErrInvalid)
	}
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

func allUTF8(vals ...string) bool {
	for _, v := range vals {
		if !utf8.ValidString(v) {
			return false
		}
	}
	return true
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && s == hex.EncodeToString(b) // lowercase only
}

// Known candidate policies. A SearchProfile with a reranker must name one of them.
const (
	// CandidatePolicyRerankV1 pools dense top-K union lexical top-K; both K are positive and
	// DenseTopK+LexicalTopK <= MaxPairs, so the pool is never silently cut down.
	CandidatePolicyRerankV1 = "rerank-v1"
	// CandidatePolicyDenseRerankV1 pools dense top-K only: LexicalTopK == 0 and DenseTopK <= MaxPairs.
	CandidatePolicyDenseRerankV1 = "dense-rerank-v1"
)

// Validate checks the profile rules and that a non-empty ID equals SearchProfileID.
func (p SearchProfile) Validate() error {
	if !allUTF8(p.ID, p.EmbeddingProfileID, p.RerankerProfileID, p.CandidatePolicy) {
		return fmt.Errorf("search profile: invalid UTF-8: %w", ErrInvalid)
	}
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
		if p.MaxPairs <= 0 || p.MaxPairs > MaxSearchPairs {
			return fmt.Errorf("search profile: max_pairs must be in (0,%d]: %w", MaxSearchPairs, ErrInvalid)
		}
		switch p.CandidatePolicy {
		case CandidatePolicyRerankV1:
			// overflow-safe: DenseTopK+LexicalTopK <= MaxPairs
			if p.DenseTopK <= 0 || p.LexicalTopK <= 0 || p.DenseTopK > p.MaxPairs || p.LexicalTopK > p.MaxPairs-p.DenseTopK {
				return fmt.Errorf("search profile: rerank-v1 needs positive top-ks with dense+lexical <= max_pairs: %w", ErrInvalid)
			}
		case CandidatePolicyDenseRerankV1:
			if p.DenseTopK <= 0 || p.LexicalTopK != 0 || p.DenseTopK > p.MaxPairs {
				return fmt.Errorf("search profile: dense-rerank-v1 needs dense top-k in (0,max_pairs] and no lexical: %w", ErrInvalid)
			}
		case "":
			return fmt.Errorf("search profile: reranker requires candidate policy: %w", ErrInvalid)
		default:
			return fmt.Errorf("search profile: unknown candidate policy: %w", ErrInvalid)
		}
	}
	if p.ID != "" && p.ID != SearchProfileID(p) {
		return fmt.Errorf("search profile: id mismatch: %w", ErrInvalid)
	}
	return nil
}

// RerankUsage reports reranker consumption. A nil field means unknown, never zero; a known
// absence of calls is 0. Values are non-negative. TotalTokens is the provider's total and is
// never synthesized from partial fields or renamed to input tokens; InputTokens is set only when
// the provider reports it separately.
type RerankUsage struct {
	// Calls is the known number of actual adapter requests.
	Calls       *int64 `json:"calls,omitempty"`
	TotalTokens *int64 `json:"total_tokens,omitempty"`
	InputTokens *int64 `json:"input_tokens,omitempty"`
}

// IsZero reports whether no field is set (all unknown).
func (u RerankUsage) IsZero() bool {
	return u.Calls == nil && u.TotalTokens == nil && u.InputTokens == nil
}

// Validate checks that set fields are non-negative.
func (u RerankUsage) Validate() error {
	for _, v := range []*int64{u.Calls, u.TotalTokens, u.InputTokens} {
		if v != nil && *v < 0 {
			return fmt.Errorf("rerank usage: negative value: %w", ErrInvalid)
		}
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
//
// Semantics: CandidatesPooled is the number of unique spans after the union, before canonical
// checks. CandidatesSubmitted is the number of documents passed to Reranker.Rerank after the
// canonical checks (not a promise that bytes reached a transport). DroppedStale/Denied/Deleted
// are mutually exclusive removals BEFORE the call. PostFiltered counts submitted candidates
// removed by the current/policy re-check after the call (output-budget cuts are not counted).
// DroppedStatus counts candidates removed BEFORE the call because of their status (status
// filter, not staleness); it is mutually exclusive with the other pre-call drops. For
// SearchEvidence it is always 0 and omitted from JSON, so existing output is unchanged.
//
// Multi-query Recall: the unit is a (query, MemoryRef) pair, unique within a query (the same
// MemoryRef under two queries counts twice). PoolCap = MaxPairs x the number of unique
// normalized queries. CandidatesPooled, CandidatesSubmitted, the Dropped* counts and PostFiltered
// are summed across queries. Usage is summed only over fully known fields; a field unknown in
// any query stays nil (never 0).
type RerankCoverage struct {
	ProfileID string `json:"profile_id,omitempty"`
	Status    string `json:"status"` // ok|unavailable|failed|not_selected
	// Detail is a bounded diagnostic without any document or query text.
	Detail              string      `json:"detail,omitempty"`
	PoolCap             int         `json:"pool_cap"`
	CandidatesPooled    int         `json:"candidates_pooled"`
	CandidatesSubmitted int         `json:"candidates_submitted"`
	DroppedStale        int         `json:"dropped_stale"`
	DroppedDenied       int         `json:"dropped_denied"`
	DroppedDeleted      int         `json:"dropped_deleted"`
	DroppedStatus       int         `json:"dropped_status,omitempty"`
	PostFiltered        int         `json:"post_filtered"`
	Usage               RerankUsage `json:"usage"`
}

// MaxRerankDetailBytes bounds RerankCoverage.Detail.
const MaxRerankDetailBytes = 256

// Validate checks the status enum, UTF-8 and bound of Detail, non-negative counts, and the
// count invariants: submitted <= pooled <= pool cap, pre-drops (stale, denied, deleted, status)
// <= pooled - submitted, post-filtered <= submitted. For ok, submitted + pre-drops == pooled. not_selected requires
// all counts zero and empty usage.
func (c RerankCoverage) Validate() error {
	switch c.Status {
	case RerankOK, RerankUnavailable, RerankFailed, RerankNotSelected:
	default:
		return fmt.Errorf("rerank coverage: unknown status: %w", ErrInvalid)
	}
	if !allUTF8(c.ProfileID, c.Detail) {
		return fmt.Errorf("rerank coverage: invalid UTF-8: %w", ErrInvalid)
	}
	if len(c.Detail) > MaxRerankDetailBytes {
		return fmt.Errorf("rerank coverage: detail too long: %w", ErrInvalid)
	}
	if c.PoolCap < 0 || c.CandidatesPooled < 0 || c.CandidatesSubmitted < 0 || c.DroppedStale < 0 || c.DroppedDenied < 0 || c.DroppedDeleted < 0 || c.DroppedStatus < 0 || c.PostFiltered < 0 {
		return fmt.Errorf("rerank coverage: negative count: %w", ErrInvalid)
	}
	if err := c.Usage.Validate(); err != nil {
		return err
	}
	if c.Status == RerankNotSelected {
		if c.PoolCap != 0 || c.CandidatesPooled != 0 || c.CandidatesSubmitted != 0 || c.DroppedStale != 0 || c.DroppedDenied != 0 || c.DroppedDeleted != 0 || c.DroppedStatus != 0 || c.PostFiltered != 0 || !c.Usage.IsZero() {
			return fmt.Errorf("rerank coverage: not_selected requires zero counts and empty usage: %w", ErrInvalid)
		}
		return nil
	}
	if c.CandidatesSubmitted > c.CandidatesPooled || c.CandidatesPooled > c.PoolCap {
		return fmt.Errorf("rerank coverage: need submitted <= pooled <= pool cap: %w", ErrInvalid)
	}
	if c.PostFiltered > c.CandidatesSubmitted {
		return fmt.Errorf("rerank coverage: post_filtered exceeds submitted: %w", ErrInvalid)
	}
	// Overflow-safe: subtract from the remainder instead of summing.
	rest := c.CandidatesPooled - c.CandidatesSubmitted
	for _, d := range []int{c.DroppedStale, c.DroppedDenied, c.DroppedDeleted, c.DroppedStatus} {
		if d > rest {
			return fmt.Errorf("rerank coverage: pre-call drops exceed pooled - submitted: %w", ErrInvalid)
		}
		rest -= d
	}
	if c.Status == RerankOK && rest != 0 {
		return fmt.Errorf("rerank coverage: ok requires submitted + drops == pooled: %w", ErrInvalid)
	}
	return nil
}
