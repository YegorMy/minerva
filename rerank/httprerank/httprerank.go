// Package httprerank implements rerank.Reranker over POST {BaseURL}/rerank for a cross-encoder
// such as BAAI/bge-reranker-v2-m3. Two providers share the exchange, the grouping and the parsing:
// "omlx" is a local oMLX server (audited: 0.7.2), "http" is another server whose usage follows the
// contract below.
//
// For "omlx" the method is audited only for the combinations in the internal allowlist (currently the
// XLM-R tokenizer.json revision of bge-reranker-v2-m3, framing "xlmr-pair/1", tokenizer limit
// 8192, oMLX 0.7.2 named in ModelRevision); New rejects anything else with ErrUnsupported.
// Query and document byte caps are fixed constants recorded in AdapterVersion.
//
// Wire format: request {model, query, documents, return_documents:false, max_length:L};
// response {model, results:[{index, relevance_score}], usage:{total_tokens}}. Results arrive
// sorted by score but carry the original index; the adapter returns scores in INPUT order.
//
// # Truncation proof (PairBound "omlx-0.7.2-usage-sum-below-max-length/1")
//
// The server silently truncates every (query, document) pair to
// effective = min(max_length, tokenizer_limit) tokens; a truncated pair is exactly
// `effective` tokens long, and usage.total_tokens is the SUM of the post-truncation pair
// lengths. The adapter always sends max_length = L (MaxPairTokens) and requires
// L <= TokenizerLimit, so effective == L. A request group is ACCEPTED only when the reported
// usage.total_tokens is a valid non-negative integer strictly below L. Then every pair in the
// group has length <= total < L, hence none reached the truncation length and none was
// truncated. Otherwise:
//
//   - a group of more than one document is discarded (its scores are never used) and split
//     into two halves, each re-requested recursively;
//   - a single-document request with total >= L means that pair is (or may be) truncated, and
//     Rerank fails with an error wrapping ErrOversizedPair and model.ErrInvalid that names only
//     the document index;
//   - missing, negative or non-integer usage means truncation cannot be verified: error
//     wrapping model.ErrInvalid.
//
// The initial grouping is greedy by a byte-length estimate (efficiency only, never a proof; see
// GroupingPolicy, which is pinned in the profile's AdapterVersion). Splitting is deterministic
// halving, so a call makes at most 2N-1 HTTP requests for N documents (a binary tree with at
// most N leaves per initial group), with no network retries and one shared ctx. If any group
// fails, Rerank returns nil scores: there is no partial success.
//
// Usage totals below 4 tokens per document are impossible under XLM-R pair framing (at least
// four special tokens per pair) and are treated as invalid usage; for "http" the minimum is
// 1 token per document.
// The proof is verified only for the audited server behaviour; it is not a guarantee for other
// servers.
//
// # Provider "http" (PairBound "usage-sum-below-max-pair-tokens/1")
//
// No server version is pinned. The acceptance rule is the same: total < MaxPairTokens. It holds for
// a server where usage.total_tokens is a sum of per-pair counts, every pair counts for at least 1,
// and a pair the server truncated counts for at least MaxPairTokens. TokenizerLimit must be the
// length at which the server really truncates. So the server may leave out the special tokens and
// may count query+document glued together instead of the pair, as long as a truncated pair loses at
// most TokenizerLimit - MaxPairTokens. A server that obeys the max_length of the request truncates
// at MaxPairTokens and has no such margin. Whoever writes the settings vouches for all this; the
// adapter does not check it.
//
// Checked case: Infinity 0.0.80 with INFINITY_LENGTHS_VIA_TOKENIZE=true, MaxPairTokens 8000. It
// ignores max_length, truncates at 8192 and counts the glued text without special tokens, capped at
// 8192. Measured over 18150 synthetic pairs, a pair was at most 6 tokens longer than its count. That
// is a measurement, not a proof for every text. Without the variable Infinity counts characters and
// the contract does not hold.
//
// # Behaviour
//
// Empty documents, an empty query, invalid UTF-8 and over-cap query/documents are refused with
// model.ErrInvalid before any request. There are no hidden retries: a failed request fails
// Rerank. Redirects are not followed (so a bearer key is never forwarded). Response bodies are
// bounded and must be strict JSON (runner.ValidateStrictJSON). Errors never contain query or
// document text, response bodies, URLs or API keys. Nothing is logged.
//
// # Usage
//
// Calls counts every HTTP attempt, including discarded split groups and failures. TotalTokens
// sums the reported totals of every 200 response with a valid count (discarded groups were
// processed too); it is nil when any attempt lacked a valid count or did not complete, or on
// overflow. InputTokens is always nil.
package httprerank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
	"github.com/YegorMy/minerva/runner"
)

const (
	// ProviderOMLX selects the local oMLX server with its audited combinations.
	ProviderOMLX = "omlx"
	// ProviderHTTP selects another server whose usage follows the "http" contract above.
	ProviderHTTP = "http"

	// PairBound identifies the truncation proof method documented above.
	PairBound = "omlx-0.7.2-usage-sum-below-max-length/1"
	// AdapterVersion is recorded in the profile of ProviderOMLX.
	AdapterVersion = "rerank-omlx/1;grouping=" + GroupingPolicy + ";caps=q4096,d8192"
	// HTTPPairBound identifies the "http" contract documented above.
	HTTPPairBound = "usage-sum-below-max-pair-tokens/1"
	// HTTPAdapterVersion is recorded in the profile of ProviderHTTP.
	HTTPAdapterVersion = "rerank-http/1;grouping=" + GroupingPolicy + ";caps=q4096,d8192"
	// GroupingPolicy pins the initial grouping and splitting rules (profile-visible, scheduling
	// only, never a proof): documents are packed greedily in input order into groups whose
	// estimated size (sum of len(query)+len(doc) in UTF-8 bytes) stays below MaxPairTokens/2,
	// each group holding at least one document; a rejected group of n>1 documents is split into
	// its first n/2 and remaining n-n/2 documents (integer halving), recursively.
	GroupingPolicy = "bytes-greedy/1"
	// omlxMinPairTokens is the smallest token count of one pair under XLM-R framing: <s> q </s></s> d </s>.
	omlxMinPairTokens = 4
	// httpMinPairTokens is the smallest usage the "http" contract allows for one pair.
	httpMinPairTokens = 1
	// DefaultFraming is the pair framing of XLM-R based cross-encoders.
	DefaultFraming = "xlmr-pair/1"

	// MaxQueryBytes and MaxDocBytes are fixed resource caps (part of AdapterVersion).
	MaxQueryBytes           = 4096
	MaxDocBytes             = 8192
	defaultTimeout          = 30 * time.Second
	defaultMaxResponseBytes = 4 << 20
	maxJSONDepth            = 16
)

// ErrOversizedPair is wrapped when a single (query, document) pair may exceed the token bound.
var ErrOversizedPair = errors.New("rerank: pair may exceed the token bound")

// ErrUnsupported is wrapped (with model.ErrInvalid) when the configuration is not an audited
// (tokenizer revision, framing, runtime) combination.
var ErrUnsupported = errors.New("rerank: configuration is not an audited combination")

// audited is the allowlist of combinations for which the usage-sum truncation proof was
// verified. The proof is meaningless for any other tokenizer, framing or runtime.
var audited = []struct {
	tokenizerRevision string
	framing           string
	tokenizerLimit    int
	runtime           string // the one "omlx:" segment of ModelRevision, exactly
}{
	{"tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d", "xlmr-pair/1", 8192, "omlx:0.7.2"},
}

var _ rerank.Reranker = (*Reranker)(nil)

// Config configures a Reranker. Zero values of optional fields select defaults.
type Config struct {
	Provider          string // required: ProviderOMLX or ProviderHTTP
	BaseURL           string // required; requests go to BaseURL + "/rerank"
	Model             string // required
	ModelRevision     string // required
	Tokenizer         string // required
	TokenizerRevision string // required
	TokenizerLimit    int    // required; for ProviderOMLX it must equal the audited limit, for ProviderHTTP it is the length at which the server truncates
	MaxPairTokens     int    // required L, 0 < L <= TokenizerLimit; sent as max_length
	Framing           string // default "xlmr-pair/1"; must be audited for ProviderOMLX

	Timeout          time.Duration // per HTTP request, default 30s
	MaxResponseBytes int           // default 4 MiB

	APIKeyEnv  string                      // optional env var NAME holding a bearer key
	LookupEnv  func(string) (string, bool) // default os.LookupEnv
	HTTPClient *http.Client                // optional
}

// Reranker is safe for concurrent use.
type Reranker struct {
	profile       model.RerankerProfile
	endpoint      string
	model         string
	limit         int64
	minPairTokens int64
	maxQuery      int
	maxDoc        int
	maxResp       int
	timeout       time.Duration
	apiKey        string
	client        *http.Client
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("rerank: "+format+": %w", append(args, model.ErrInvalid)...)
}

// New validates cfg and returns a Reranker with a fixed, validated profile.
func New(cfg Config) (*Reranker, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid("BaseURL must be an http(s) URL without credentials, query or fragment")
	}
	switch {
	case cfg.Provider != ProviderOMLX && cfg.Provider != ProviderHTTP:
		return nil, invalid("Provider must be omlx or http")
	case cfg.Model == "":
		return nil, invalid("Model is required")
	case cfg.ModelRevision == "":
		return nil, invalid("ModelRevision is required")
	case cfg.Tokenizer == "":
		return nil, invalid("Tokenizer is required")
	case cfg.TokenizerRevision == "":
		return nil, invalid("TokenizerRevision is required")
	case cfg.TokenizerLimit <= 0:
		return nil, invalid("TokenizerLimit must be positive")
	case cfg.MaxPairTokens <= 0:
		return nil, invalid("MaxPairTokens must be positive")
	case cfg.MaxPairTokens > cfg.TokenizerLimit:
		return nil, invalid("MaxPairTokens must not exceed TokenizerLimit")
	case cfg.Timeout < 0 || cfg.MaxResponseBytes < 0:
		return nil, invalid("limits must not be negative")
	case !utf8.ValidString(cfg.Framing):
		return nil, invalid("Framing is not valid UTF-8")
	}
	framing := cfg.Framing
	if framing == "" {
		framing = DefaultFraming
	}
	pairBound, adapterVersion, minPair := PairBound, AdapterVersion, int64(omlxMinPairTokens)
	if cfg.Provider == ProviderOMLX {
		supported := false
		for _, a := range audited {
			if a.tokenizerRevision == cfg.TokenizerRevision && a.framing == framing && runtimeSegment(cfg.ModelRevision) == a.runtime {
				if cfg.TokenizerLimit != a.tokenizerLimit {
					return nil, fmt.Errorf("rerank: TokenizerLimit must equal the audited limit %d: %w: %w", a.tokenizerLimit, ErrUnsupported, model.ErrInvalid)
				}
				supported = true
			}
		}
		if !supported {
			return nil, fmt.Errorf("rerank: tokenizer revision, framing or runtime is not audited: %w: %w", ErrUnsupported, model.ErrInvalid)
		}
	} else {
		pairBound, adapterVersion, minPair = HTTPPairBound, HTTPAdapterVersion, httpMinPairTokens
	}
	r := &Reranker{
		endpoint:      strings.TrimRight(cfg.BaseURL, "/") + "/rerank",
		model:         cfg.Model,
		limit:         int64(cfg.MaxPairTokens),
		minPairTokens: minPair,
		maxQuery:      MaxQueryBytes,
		maxDoc:        MaxDocBytes,
		maxResp:       orInt(cfg.MaxResponseBytes, defaultMaxResponseBytes),
		timeout:       cfg.Timeout,
	}
	if r.timeout == 0 {
		r.timeout = defaultTimeout
	}
	if cfg.APIKeyEnv != "" {
		lookup := cfg.LookupEnv
		if lookup == nil {
			lookup = os.LookupEnv
		}
		v, ok := lookup(cfg.APIKeyEnv)
		v = strings.TrimSpace(v)
		if !ok || v == "" {
			return nil, invalid("environment variable %s is not set or empty", cfg.APIKeyEnv)
		}
		r.apiKey = v
	}
	client := http.Client{}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r.client = &client
	p := model.RerankerProfile{
		Provider: cfg.Provider, Model: cfg.Model, ModelRevision: cfg.ModelRevision,
		Tokenizer: cfg.Tokenizer, TokenizerRevision: cfg.TokenizerRevision,
		MaxPairTokens: cfg.MaxPairTokens, PairBound: pairBound, Framing: framing,
		Instruction: "", ScoreConvention: model.ScoreProbability,
		TruncationPolicy: model.TruncationReject, AdapterVersion: adapterVersion,
	}
	p.ID = model.RerankerProfileID(p)
	if err := p.Validate(); err != nil {
		return nil, err
	}
	r.profile = p
	return r, nil
}

// runtimeSegment splits revision on ';' and returns the single segment starting with "omlx:".
// It returns "" when there is none or more than one (repeated or conflicting runtimes).
func runtimeSegment(revision string) string {
	found := ""
	for _, seg := range strings.Split(revision, ";") {
		if strings.HasPrefix(seg, "omlx:") {
			if found != "" {
				return ""
			}
			found = seg
		}
	}
	return found
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// Profile returns the profile fixed at New.
func (r *Reranker) Profile() model.RerankerProfile { return r.profile }

type request struct {
	Model           string   `json:"model"`
	Query           string   `json:"query"`
	Documents       []string `json:"documents"`
	ReturnDocuments bool     `json:"return_documents"`
	MaxLength       int64    `json:"max_length"`
}

type envelope struct {
	Model   json.RawMessage `json:"model"`
	Results json.RawMessage `json:"results"`
	Usage   *struct {
		TotalTokens json.RawMessage `json:"total_tokens"`
	} `json:"usage"`
}

type resultItem struct {
	Index          *int     `json:"index"`
	RelevanceScore *float64 `json:"relevance_score"`
}

// meter accounts HTTP attempts and token consumption (see the package documentation).
type meter struct {
	calls    int64
	tokens   int64
	known    bool
	overflow bool
}

func (m *meter) add(tok int64) {
	if tok > math.MaxInt64-m.tokens {
		m.overflow = true
		return
	}
	m.tokens += tok
}

func (m *meter) usage() model.RerankUsage {
	c := m.calls
	u := model.RerankUsage{Calls: &c}
	if m.known && !m.overflow {
		t := m.tokens
		u.TotalTokens = &t
	}
	return u
}

// Rerank scores every document against query and returns the scores in input order.
func (r *Reranker) Rerank(ctx context.Context, query string, docs []string) ([]float64, model.RerankUsage, error) {
	m := &meter{known: true}
	fail := func(err error) ([]float64, model.RerankUsage, error) {
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		}
		return nil, m.usage(), err
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	switch {
	case len(docs) == 0:
		return fail(invalid("no documents"))
	case query == "":
		return fail(invalid("query is empty"))
	case !utf8.ValidString(query):
		return fail(invalid("query is not valid UTF-8"))
	case len(query) > r.maxQuery:
		return fail(invalid("query exceeds the byte limit"))
	}
	for i, d := range docs {
		switch {
		case d == "":
			return fail(invalid("document %d is empty", i))
		case !utf8.ValidString(d):
			return fail(invalid("document %d is not valid UTF-8", i))
		case len(d) > r.maxDoc:
			return fail(invalid("document %d exceeds the byte limit", i))
		}
	}
	scores := make([]float64, len(docs))
	// Greedy initial grouping by byte estimate, target below L/2. Efficiency only.
	target := int(r.limit / 2)
	var groups [][]int
	var cur []int
	sum := 0
	for i, d := range docs {
		est := len(query) + len(d)
		if len(cur) > 0 && sum+est >= target {
			groups = append(groups, cur)
			cur, sum = nil, 0
		}
		cur = append(cur, i)
		sum += est
	}
	groups = append(groups, cur)
	for _, g := range groups {
		if err := r.process(ctx, m, query, docs, g, scores); err != nil {
			return fail(err)
		}
	}
	if err := rerank.ValidateScores(len(docs), scores); err != nil {
		return fail(err)
	}
	return scores, m.usage(), nil
}

// process requests group g (original document indexes), accepting it only when the usage
// proves no pair was truncated, otherwise splitting it.
func (r *Reranker) process(ctx context.Context, m *meter, query string, docs []string, g []int, scores []float64) error {
	texts := make([]string, len(g))
	for i, idx := range g {
		texts[i] = docs[idx]
	}
	got, total, err := r.request(ctx, m, query, texts)
	if err != nil {
		return err
	}
	if total < 0 {
		return invalid("cannot verify truncation")
	}
	if total >= r.limit {
		if len(g) == 1 {
			return fmt.Errorf("rerank: document %d: %w: %w", g[0], ErrOversizedPair, model.ErrInvalid)
		}
		mid := len(g) / 2
		if err := r.process(ctx, m, query, docs, g[:mid], scores); err != nil {
			return err
		}
		return r.process(ctx, m, query, docs, g[mid:], scores)
	}
	for i, idx := range g {
		scores[idx] = got[i]
	}
	return nil
}

// request performs one HTTP exchange for one group and returns the scores in group order and
// the verified usage total (-1 when absent or invalid).
func (r *Reranker) request(ctx context.Context, m *meter, query string, texts []string) ([]float64, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	body, err := json.Marshal(request{Model: r.model, Query: query, Documents: texts, ReturnDocuments: false, MaxLength: r.limit})
	if err != nil {
		m.known = false
		return nil, 0, invalid("cannot encode request")
	}
	actx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(actx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		m.known = false
		return nil, 0, errors.New("rerank: bad request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	m.calls++
	resp, err := r.client.Do(req)
	if err != nil {
		m.known = false
		return nil, 0, errors.New("rerank: transport error")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		m.known = false
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, 0, fmt.Errorf("rerank: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(r.maxResp)+1))
	if err != nil {
		m.known = false
		return nil, 0, errors.New("rerank: read error")
	}
	got, total, err := r.parse(raw, len(texts))
	// A valid count is accounted even when the rest of the response fails validation.
	if total < 0 {
		m.known = false
	} else {
		m.add(total)
	}
	if err != nil {
		return nil, 0, err
	}
	return got, total, nil
}

// parse validates a 200 body. total is the verified usage count, or -1 when the body is not
// trustworthy or the count is missing, negative, non-integer or impossibly small; it is
// returned even when later validation fails.
func (r *Reranker) parse(raw []byte, n int) ([]float64, int64, error) {
	if len(raw) > r.maxResp {
		return nil, -1, invalid("response too large")
	}
	if err := runner.ValidateStrictJSON(raw, maxJSONDepth); err != nil {
		return nil, -1, invalid("response is not strict JSON")
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, -1, invalid("malformed response")
	}
	// Usage is read from the envelope first, independent of the scores.
	total := int64(-1)
	if env.Usage != nil && len(env.Usage.TotalTokens) > 0 {
		if v, err := strconv.ParseInt(string(env.Usage.TotalTokens), 10, 64); err == nil && v >= int64(n)*r.minPairTokens {
			total = v
		}
	}
	var gotModel string
	if err := json.Unmarshal(env.Model, &gotModel); err != nil || gotModel == "" || gotModel != r.model {
		return nil, total, invalid("response model missing or mismatched")
	}
	var results []resultItem
	if err := json.Unmarshal(env.Results, &results); err != nil {
		return nil, total, invalid("malformed results")
	}
	if len(results) != n {
		return nil, total, invalid("response has %d results for %d documents", len(results), n)
	}
	scores := make([]float64, n)
	seen := make([]bool, n)
	for _, res := range results {
		if res.Index == nil || *res.Index < 0 || *res.Index >= n || seen[*res.Index] {
			return nil, total, invalid("response index missing, out of range or duplicated")
		}
		if res.RelevanceScore == nil || math.IsNaN(*res.RelevanceScore) || math.IsInf(*res.RelevanceScore, 0) || *res.RelevanceScore < 0 || *res.RelevanceScore > 1 {
			return nil, total, invalid("response score missing, non-finite or outside [0,1]")
		}
		seen[*res.Index] = true
		scores[*res.Index] = *res.RelevanceScore
	}
	return scores, total, nil
}
