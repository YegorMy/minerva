// Package openaicompat implements embed.Embedder for servers that speak the
// OpenAI-compatible POST {BaseURL}/embeddings protocol (first target: a local
// oMLX server serving bge-m3-mlx-fp16).
//
// Policy:
//
//   - No requested truncation. The request carries neither "truncation" nor
//     "dimensions". Field note: oMLX 0.7.2 silently truncates each input at the
//     model limit by default, and with truncation:false it embeds past the
//     model's 8194 position limit without an error. Empty, invalid UTF-8 and
//     over-MaxInputRunes inputs are refused before any request, but that cap
//     does not by itself prevent truncation (next bullet).
//   - MaxInputRunes is only a resource cap, NOT a proof against truncation.
//     Unicode normalisation such as NFKC can expand one rune into many tokens,
//     so a text inside the rune limit can still exceed the model's token limit.
//   - TruncationTokens is the verified guard (set it to 8192 for oMLX bge-m3).
//     It is verified only for the pinned oMLX 0.7.2 behaviour: each input is
//     truncated to 8192 tokens and usage.prompt_tokens is the SUM of the
//     post-truncation counts. It is not a guarantee for every OpenAI-compatible
//     server. When enabled: every response must carry a non-negative token
//     count (else ErrInvalid "cannot verify truncation"); a batch reporting a
//     total below TruncationTokens is accepted, since no item can have been
//     truncated; otherwise a multi-text batch is discarded and each text is
//     re-embedded in its own request, and any single request reporting at least
//     TruncationTokens fails with ErrInvalid naming the input index only.
//   - No prefixes. Retrieval applies QueryPrep/DocumentPrep before calling the
//     adapter; the adapter only records them in the profile.
//   - No normalisation. Vectors are returned exactly as the server sent them
//     (as float32); retrieval refuses wrong dimensions, non-finite, zero or
//     mis-declared-normalised vectors.
//   - Fail closed. The response must contain exactly one vector per input, with
//     unique in-range indexes, the configured dimension, finite values, and (if
//     the server names a model) the requested model.
//   - Secrets stay out of errors: error text never contains input text, response
//     bodies, URLs or API key values. Nothing is logged.
//
// Usage: Calls counts HTTP attempts, i.e. every request sent, whatever its
// outcome (retries, error responses, transport errors, responses that fail
// validation, discarded truncation batches and singleton re-requests). InputTokens sums the reported usage.prompt_tokens (falling back to
// usage.total_tokens) of 200
// responses that parsed with a valid count. It is known only when every
// attempt was such a 200: a transport error, a 429 or any other non-200
// status, or a 200 without a valid count or that failed validation makes it nil
// (unknown total consumption), as does int64 overflow of the sum. No assumption
// is made that a rejected request cost zero tokens. A negative reported count
// is ErrInvalid. When Embed fails, Calls is the number of attempts so far and
// InputTokens is nil.
//
// The adapter never follows redirects, so a bearer key is not forwarded.
package openaicompat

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
	"sync"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
)

const (
	maxConcurrency        = 16
	defaultConcurrency    = 1
	defaultMaxBatchInputs = 64
	defaultMaxBatchBytes  = 16 << 10
	defaultTimeout        = 60 * time.Second
	defaultMaxRetries     = 2
	defaultRetryBase      = 500 * time.Millisecond
	maxBackoff            = 30 * time.Second
	maxResponseBytes      = 64 << 20
)

var _ embed.Embedder = (*Embedder)(nil)

// Config configures an Embedder. Zero values of optional fields select defaults.
type Config struct {
	BaseURL       string // required, e.g. http://127.0.0.1:3999/v1; requests go to BaseURL + "/embeddings"
	Provider      string // required profile label, e.g. "omlx"
	Model         string // required
	ModelRevision string // required exact checkpoint identity supplied by the caller
	Dimensions    int    // required, > 0
	Normalized    bool   // declared, not enforced here
	Tokenizer     string // required
	MaxTokens     int    // required, > 0
	QueryPrep     string // recorded in the profile only
	DocumentPrep  string // recorded in the profile only

	MaxInputRunes  int // required, > 0; per-text local guard
	MaxBatchInputs int // default 64
	MaxBatchBytes  int // default 16 KiB of UTF-8 text per request, so typical batches stay under 8192 tokens

	// TruncationTokens enables the usage-based truncation check when > 0 (8192 for
	// oMLX bge-m3); 0 disables it. See the package documentation.
	TruncationTokens int

	// Concurrency is the number of embedding requests Embed keeps in flight (default 1,
	// max 16). It changes speed only: results, the profile and usage of a successful call are identical;
	// on error the call count may include already-sent concurrent requests.
	Concurrency int

	Timeout        time.Duration // per HTTP attempt, default 60s
	MaxRetries     int           // default 2 (0 selects the default; use a negative value for no retries)
	RetryBaseDelay time.Duration // default 500ms; tests may shrink it

	APIKeyEnv  string                      // optional env var NAME holding a bearer key
	LookupEnv  func(string) (string, bool) // default os.LookupEnv
	HTTPClient *http.Client                // optional
}

// Embedder is safe for concurrent use.
type Embedder struct {
	profile     model.EmbeddingProfile
	endpoint    string
	model       string
	dims        int
	maxRunes    int
	maxInputs   int
	maxBytes    int
	truncTok    int64
	concurrency int
	timeout     time.Duration
	maxRetries  int
	retryBase   time.Duration
	apiKey      string
	client      *http.Client
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("openaicompat: "+format+": %w", append(args, model.ErrInvalid)...)
}

// New validates cfg and returns an Embedder with a fixed profile.
func New(cfg Config) (*Embedder, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid("BaseURL must be an http(s) URL without credentials, query or fragment")
	}
	switch {
	case cfg.Provider == "":
		return nil, invalid("Provider is required")
	case cfg.Model == "":
		return nil, invalid("Model is required")
	case cfg.ModelRevision == "":
		return nil, invalid("ModelRevision is required")
	case cfg.Tokenizer == "":
		return nil, invalid("Tokenizer is required")
	case cfg.Dimensions <= 0:
		return nil, invalid("Dimensions must be positive")
	case cfg.MaxTokens <= 0:
		return nil, invalid("MaxTokens must be positive")
	case cfg.MaxInputRunes <= 0:
		return nil, invalid("MaxInputRunes must be positive")
	case cfg.MaxBatchInputs < 0 || cfg.MaxBatchBytes < 0 || cfg.TruncationTokens < 0 || cfg.Concurrency < 0 || cfg.Timeout < 0 || cfg.RetryBaseDelay < 0:
		return nil, invalid("batch, timeout and delay limits must not be negative")
	case cfg.Concurrency > maxConcurrency:
		return nil, invalid("Concurrency must be at most %d", maxConcurrency)
	}
	e := &Embedder{
		endpoint:    strings.TrimRight(cfg.BaseURL, "/") + "/embeddings",
		model:       cfg.Model,
		dims:        cfg.Dimensions,
		maxRunes:    cfg.MaxInputRunes,
		maxInputs:   orInt(cfg.MaxBatchInputs, defaultMaxBatchInputs),
		maxBytes:    orInt(cfg.MaxBatchBytes, defaultMaxBatchBytes),
		truncTok:    int64(cfg.TruncationTokens),
		concurrency: orInt(cfg.Concurrency, defaultConcurrency),
		timeout:     cfg.Timeout,
		maxRetries:  cfg.MaxRetries,
		retryBase:   cfg.RetryBaseDelay,
	}
	if e.timeout == 0 {
		e.timeout = defaultTimeout
	}
	if e.retryBase == 0 {
		e.retryBase = defaultRetryBase
	}
	switch {
	case e.maxRetries == 0:
		e.maxRetries = defaultMaxRetries
	case e.maxRetries < 0:
		e.maxRetries = 0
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
		e.apiKey = v
	}
	client := http.Client{}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	e.client = &client
	p := model.EmbeddingProfile{
		Provider: cfg.Provider, Model: cfg.Model, ModelRevision: cfg.ModelRevision,
		Dimensions: cfg.Dimensions, Metric: "cosine", Normalized: cfg.Normalized,
		QueryPrep: cfg.QueryPrep, DocumentPrep: cfg.DocumentPrep,
		Tokenizer: cfg.Tokenizer, MaxTokens: cfg.MaxTokens,
	}
	p.ID = model.EmbeddingProfileID(p)
	e.profile = p
	return e, nil
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func (e *Embedder) DocumentReusePolicy() string {
	return fmt.Sprintf("openai-compatible/v1/runes=%d/truncation=%d", e.maxRunes, e.truncTok)
}

// Profile returns the profile fixed at New.
func (e *Embedder) Profile() model.EmbeddingProfile { return e.profile }

type request struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format"`
}

type response struct {
	Data []struct {
		Embedding []*float64 `json:"embedding"`
		Index     *int       `json:"index"`
	} `json:"data"`
	Model string `json:"model"`
	Usage *struct {
		PromptTokens *int64 `json:"prompt_tokens"`
		TotalTokens  *int64 `json:"total_tokens"`
	} `json:"usage"`
}

// Embed validates every text, then embeds them in ordered batches.
func (e *Embedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	var calls int64
	usage := func(tokens *int64) model.Usage { c := calls; return model.Usage{Calls: &c, InputTokens: tokens} }
	if err := ctx.Err(); err != nil {
		return nil, usage(nil), err
	}
	if kind != embed.KindQuery && kind != embed.KindDocument {
		return nil, usage(nil), invalid("unknown embedding kind")
	}
	for i, t := range texts {
		switch {
		case t == "":
			return nil, usage(nil), invalid("text %d is empty", i)
		case !utf8.ValidString(t):
			return nil, usage(nil), invalid("text %d is not valid UTF-8", i)
		case utf8.RuneCountInString(t) > e.maxRunes:
			return nil, usage(nil), invalid("text %d exceeds the input limit", i)
		}
	}
	if len(texts) == 0 {
		zero := int64(0)
		return [][]float32{}, usage(&zero), nil
	}
	m := &meter{known: true}
	finish := func(err error) ([][]float32, model.Usage, error) {
		calls = m.calls
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		}
		return nil, usage(nil), err
	}
	// Batch boundaries are fixed up front, so the result does not depend on concurrency.
	var spans [][2]int
	for start := 0; start < len(texts); {
		end, size := start, 0
		for end < len(texts) && end-start < e.maxInputs && (end == start || size+len(texts[end]) <= e.maxBytes) {
			size += len(texts[end])
			end++
		}
		spans = append(spans, [2]int{start, end})
		start = end
	}
	results := make([][][]float32, len(spans))
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
		jobs     = make(chan int)
	)
	for w := min(e.concurrency, len(spans)); w > 0; w-- {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if wctx.Err() != nil {
					continue
				}
				vecs, err := e.embedSpan(wctx, m, texts, spans[i][0], spans[i][1])
				if err != nil {
					once.Do(func() { firstErr = err; cancel() })
					continue
				}
				results[i] = vecs
			}
		}()
	}
feed:
	for i := range spans {
		select {
		case jobs <- i:
		case <-wctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return finish(firstErr)
	}
	if cerr := ctx.Err(); cerr != nil {
		return finish(cerr)
	}
	out := make([][]float32, 0, len(texts))
	for _, r := range results {
		out = append(out, r...)
	}
	if len(out) != len(texts) {
		return finish(invalid("internal: incomplete embedding result"))
	}
	calls = m.calls
	return out, usage(m.total()), nil
}

// embedSpan embeds texts[start:end] as one batch, with the truncation check.
func (e *Embedder) embedSpan(ctx context.Context, m *meter, texts []string, start, end int) ([][]float32, error) {
	batch := texts[start:end]
	vecs, tok, err := e.embedBatch(ctx, m, batch)
	if err != nil {
		return nil, err
	}
	if e.truncTok > 0 {
		if tok == nil || *tok < 0 {
			return nil, invalid("cannot verify truncation")
		}
		if *tok >= e.truncTok {
			if len(batch) == 1 {
				return nil, invalid("input %d may exceed model token limit", start)
			}
			// Discard the batch: its vectors may include a truncated item.
			vecs = vecs[:0:0]
			for i, t := range batch {
				v, tk, err := e.embedBatch(ctx, m, []string{t})
				if err != nil {
					return nil, err
				}
				if tk == nil || *tk < 0 {
					return nil, invalid("cannot verify truncation")
				}
				if *tk >= e.truncTok {
					return nil, invalid("input %d may exceed model token limit", start+i)
				}
				vecs = append(vecs, v...)
			}
		}
	}
	return vecs, nil
}

// meter accounts HTTP attempts and token consumption. calls counts every
// request sent with client.Do, whatever its outcome. tokens sums the counts of
// 200 responses that parsed with a valid count. known stays true only while
// every attempt was such a 200: any other outcome (transport error, 429, any
// other non-200 status, or a 200 without a valid count or that failed
// validation) makes total consumption unknown. No assumption is made that a
// rejected request cost zero tokens.
type meter struct {
	mu       sync.Mutex // Embed workers share one meter
	calls    int64
	tokens   int64
	known    bool
	overflow bool
}

func (m *meter) call() {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
}

func (m *meter) unknown() {
	m.mu.Lock()
	m.known = false
	m.mu.Unlock()
}

func (m *meter) add(tok *int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case tok == nil:
		m.known = false
	case *tok > math.MaxInt64-m.tokens:
		m.overflow = true
	default:
		m.tokens += *tok
	}
}

func (m *meter) total() *int64 {
	if !m.known || m.overflow {
		return nil
	}
	t := m.tokens
	return &t
}

func (e *Embedder) embedBatch(ctx context.Context, m *meter, batch []string) ([][]float32, *int64, error) {
	body, err := json.Marshal(request{Model: e.model, Input: batch, EncodingFormat: "float"})
	if err != nil {
		return nil, nil, invalid("cannot encode request")
	}
	for attempt := 0; ; attempt++ {
		raw, status, retryAfter, err := e.attempt(ctx, m, body)
		retryable := false
		switch {
		case err != nil:
			m.unknown()
			retryable = true
		case status == http.StatusOK:
			vecs, tok, perr := e.parse(raw, len(batch))
			if perr != nil || tok == nil {
				m.unknown()
			} else {
				m.add(tok)
			}
			if cerr := ctx.Err(); cerr != nil {
				return nil, nil, cerr
			}
			return vecs, tok, perr
		default:
			m.unknown()
			retryable = status == 429 || status == 500 || status == 502 || status == 503 || status == 504
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, nil, cerr
		}
		if !retryable {
			return nil, nil, fmt.Errorf("openaicompat: HTTP %d (attempts: %d)", status, attempt+1)
		}
		if attempt >= e.maxRetries {
			if err != nil {
				return nil, nil, fmt.Errorf("openaicompat: request failed (attempts: %d)", attempt+1)
			}
			return nil, nil, fmt.Errorf("openaicompat: HTTP %d (attempts: %d)", status, attempt+1)
		}
		delay := e.backoff(attempt)
		if retryAfter >= 0 {
			delay = retryAfter
		}
		if err := sleep(ctx, delay); err != nil {
			return nil, nil, err
		}
	}
}

// attempt performs one HTTP exchange. err is non-nil for transport failures;
// retryAfter is -1 when absent.
func (e *Embedder) attempt(ctx context.Context, m *meter, body []byte) (raw []byte, status int, retryAfter time.Duration, err error) {
	actx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(actx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, -1, errors.New("bad request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}
	m.call()
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, 0, -1, errors.New("transport error")
	}
	defer resp.Body.Close()
	retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, resp.StatusCode, retryAfter, nil
	}
	raw, err = io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, 0, -1, errors.New("read error")
	}
	return raw, resp.StatusCode, -1, nil
}

func parseRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return -1
	}
	d := time.Duration(n) * time.Second
	if n > int(maxBackoff/time.Second) {
		d = maxBackoff
	}
	return d
}

func (e *Embedder) backoff(attempt int) time.Duration {
	d := e.retryBase
	for i := 0; i < attempt && d < maxBackoff; i++ {
		d *= 2
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	return d
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (e *Embedder) parse(raw []byte, n int) ([][]float32, *int64, error) {
	if len(raw) > maxResponseBytes {
		return nil, nil, invalid("response too large")
	}
	var r response
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, nil, invalid("malformed response")
	}
	if r.Model != "" && r.Model != e.model {
		return nil, nil, invalid("response model mismatch")
	}
	if len(r.Data) != n {
		return nil, nil, invalid("response has %d vectors for %d inputs", len(r.Data), n)
	}
	vecs := make([][]float32, n)
	for _, d := range r.Data {
		if d.Index == nil || *d.Index < 0 || *d.Index >= n || vecs[*d.Index] != nil {
			return nil, nil, invalid("response index missing, out of range or duplicated")
		}
		if len(d.Embedding) != e.dims {
			return nil, nil, invalid("response vector has wrong dimension")
		}
		v := make([]float32, len(d.Embedding))
		for i, x := range d.Embedding {
			if x == nil {
				return nil, nil, invalid("response vector has null coordinate")
			}
			f := float32(*x)
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				return nil, nil, invalid("response vector has non-finite value")
			}
			v[i] = f
		}
		vecs[*d.Index] = v
	}
	var tok *int64
	if r.Usage != nil {
		switch {
		case r.Usage.PromptTokens != nil:
			tok = r.Usage.PromptTokens
		case r.Usage.TotalTokens != nil:
			tok = r.Usage.TotalTokens
		}
	}
	if tok != nil {
		if *tok < 0 {
			return nil, nil, invalid("response reports negative token count")
		}
		v := *tok
		tok = &v
	}
	return vecs, tok, nil
}
