package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"regexp"
	"sync"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed"
	"aluna/minerva/embed/openaicompat"
	"aluna/minerva/embed/voyage"
	"aluna/minerva/model"
)

const maxEmbeddingConfig = 64 << 10

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// embeddingConfig is the on-disk embedding profile. It holds public model metadata and an
// environment variable NAME, never a key.
type embeddingConfig struct {
	Provider         string `json:"provider"`
	BaseURL          string `json:"base_url"`
	Model            string `json:"model"`
	ModelRevision    string `json:"model_revision"`
	Dimensions       int    `json:"dimensions"`
	Normalized       bool   `json:"normalized"`
	Tokenizer        string `json:"tokenizer"`
	MaxTokens        int    `json:"max_tokens"`
	MaxInputRunes    int    `json:"max_input_runes"`
	TruncationTokens int    `json:"truncation_tokens"`
	QueryPrep        string `json:"query_prep"`
	DocumentPrep     string `json:"document_prep"`
	APIKeyEnv        string `json:"api_key_env"`
}

const (
	providerOpenAICompat = "openai-compatible"
	providerVoyage       = "voyage"
)

// loadEmbedder reads and validates the config, applies the privacy guard and builds the
// embedder. It performs no network call and never opens the data directory. purpose is
// "build" or "search" and only shapes the refusal text.
func loadEmbedder(path string, allowHosted bool, purpose string) (embed.Embedder, error) {
	cfg, err := readEmbeddingConfig(path)
	if err != nil {
		return nil, err
	}
	if cfg.APIKeyEnv != "" && !envNamePattern.MatchString(cfg.APIKeyEnv) {
		return nil, errors.New("embedding config: api_key_env must be an environment variable NAME")
	}
	hosted := false
	switch cfg.Provider {
	case providerVoyage:
		hosted = true
		if cfg.BaseURL != "" || cfg.ModelRevision != "" || cfg.Normalized || cfg.Tokenizer != "" || cfg.MaxTokens != 0 || cfg.MaxInputRunes != 0 || cfg.TruncationTokens != 0 || cfg.QueryPrep != "" || cfg.DocumentPrep != "" {
			return nil, errors.New("embedding config: voyage accepts only provider, model, dimensions and api_key_env")
		}
	case providerOpenAICompat:
		u, err := url.Parse(cfg.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return nil, errors.New("embedding config: base_url must be an http(s) URL without credentials")
		}
		hosted = !isLoopbackHost(u.Hostname())
	default:
		return nil, errors.New("embedding config: provider must be openai-compatible or voyage")
	}
	if hosted && !allowHosted {
		what := "the query text"
		if purpose == "build" {
			what = "the archive text (conversation content)"
		}
		return nil, fmt.Errorf("embedding config targets a remote service and would send %s off this machine; pass --allow-hosted only if you accept that", what)
	}
	if cfg.Provider == providerVoyage {
		e, err := voyage.New(voyage.Config{Model: cfg.Model, Dimensions: cfg.Dimensions, APIKeyEnv: cfg.APIKeyEnv})
		if err != nil {
			return nil, errors.New("embedding config: invalid voyage settings or API key environment variable is unset")
		}
		return e, nil
	}
	e, err := openaicompat.New(openaicompat.Config{
		BaseURL: cfg.BaseURL, Provider: providerOpenAICompat, Model: cfg.Model, ModelRevision: cfg.ModelRevision,
		Dimensions: cfg.Dimensions, Normalized: cfg.Normalized, Tokenizer: cfg.Tokenizer, MaxTokens: cfg.MaxTokens,
		QueryPrep: cfg.QueryPrep, DocumentPrep: cfg.DocumentPrep, MaxInputRunes: cfg.MaxInputRunes,
		TruncationTokens: cfg.TruncationTokens, APIKeyEnv: cfg.APIKeyEnv,
	})
	if err != nil {
		return nil, errors.New("embedding config: invalid openai-compatible settings or API key environment variable is unset")
	}
	return e, nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func readEmbeddingConfig(path string) (embeddingConfig, error) {
	var cfg embeddingConfig
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return cfg, errors.New("embedding config must be a readable regular JSON file")
	}
	f, err := os.Open(path)
	if err != nil {
		return cfg, errors.New("cannot open embedding config")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxEmbeddingConfig+1))
	if err != nil {
		return cfg, errors.New("cannot read embedding config")
	}
	if len(b) > maxEmbeddingConfig {
		return cfg, errors.New("embedding config exceeds 64 KiB")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&cfg); err != nil {
		return cfg, errors.New("invalid embedding config JSON; see evidence build --help")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return cfg, errors.New("unexpected trailing embedding config JSON")
	}
	return cfg, nil
}

// usageEmbedder sums provider usage through the public Embedder contract. Input tokens are
// reported only when every call reported them.
type usageEmbedder struct {
	embed.Embedder
	mu       sync.Mutex
	calls    int64
	tokens   int64
	callsOK  bool
	tokensOK bool
}

func newUsageEmbedder(e embed.Embedder) *usageEmbedder {
	return &usageEmbedder{Embedder: e, callsOK: true, tokensOK: true}
}

func (u *usageEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	v, use, err := u.Embedder.Embed(ctx, kind, texts)
	u.mu.Lock()
	u.callsOK = u.callsOK && addCount(&u.calls, use.Calls)
	u.tokensOK = u.tokensOK && addCount(&u.tokens, use.InputTokens)
	u.mu.Unlock()
	return v, use, err
}

// addCount adds *n into *total with overflow checking and reports whether the total is
// still known. A nil, negative or overflowing count makes it unknown.
func addCount(total *int64, n *int64) bool {
	if n == nil || *n < 0 || *total > math.MaxInt64-*n {
		return false
	}
	*total += *n
	return true
}

type usageReceipt struct {
	Calls       *int64 `json:"calls"`
	InputTokens *int64 `json:"input_tokens"`
}

func (u *usageEmbedder) snapshot() *usageReceipt {
	u.mu.Lock()
	defer u.mu.Unlock()
	r := &usageReceipt{}
	if u.callsOK {
		c := u.calls
		r.Calls = &c
	}
	if u.tokensOK && u.calls > 0 {
		t := u.tokens
		r.InputTokens = &t
	}
	return r
}

type buildReceipt struct {
	Space       string            `json:"space"`
	Manifest    manifestReceipt   `json:"manifest"`
	Generations []generationEntry `json:"generations"`
}

type manifestReceipt struct {
	SHA256 string `json:"sha256"`
	Chunks int    `json:"chunks"`
}

type generationEntry struct {
	Kind         model.GenerationKind `json:"kind"`
	GenerationID string               `json:"generation_id"`
	State        string               `json:"state"`
	Documents    *int64               `json:"documents"`
	Vectors      *int64               `json:"vectors"`
	ElapsedMS    int64                `json:"elapsed_ms"`
	Usage        *usageReceipt        `json:"usage,omitempty"`
}

// phaseProgress prints phase transitions and a periodic elapsed line on stderr. It invents
// no totals. stop joins the ticker goroutine.
type phaseProgress struct {
	mu      sync.Mutex
	w       io.Writer
	phase   string
	started time.Time
	done    chan struct{}
	stopped chan struct{}
}

func startPhaseProgress(w io.Writer, mode string) *phaseProgress {
	p := &phaseProgress{w: w, started: time.Now(), done: make(chan struct{}), stopped: make(chan struct{})}
	if mode == "never" || w == nil {
		p.w = nil
		close(p.stopped)
		return p
	}
	go func() {
		defer close(p.stopped)
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-p.done:
				return
			case <-t.C:
				p.line("")
			}
		}
	}()
	return p
}

func (p *phaseProgress) line(suffix string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.w == nil || p.phase == "" {
		return
	}
	fmt.Fprintf(p.w, "minerva: evidence: %s%s | %s\n", p.phase, suffix, time.Since(p.started).Round(time.Second))
}

func (p *phaseProgress) set(phase string) {
	p.mu.Lock()
	p.phase = phase
	p.mu.Unlock()
	p.line("")
}

func (p *phaseProgress) stop(err error) {
	select {
	case <-p.done:
	default:
		close(p.done)
	}
	<-p.stopped
	status := " complete"
	if err != nil {
		status = " failed"
		if errors.Is(err, context.Canceled) {
			status = " cancelled"
		}
	}
	p.mu.Lock()
	if p.phase == "" {
		p.phase = "build"
	}
	p.mu.Unlock()
	p.line(status)
}

func runEvidenceBuild(ctx context.Context, svc *minerva.Service, auth model.Auth, o commandOptions, emb *usageEmbedder, errOut io.Writer) (rec buildReceipt, err error) {
	prog := startPhaseProgress(errOut, o.progress)
	defer func() { prog.stop(err) }()
	prog.set("planning chunk manifest")
	plan, err := svc.PlanEvidenceIndex(ctx, auth, o.space, model.ProjectionProfile{})
	if err != nil {
		return rec, err
	}
	rec = buildReceipt{Space: o.space, Manifest: manifestReceipt{SHA256: plan.SHA256, Chunks: len(plan.Chunks)}}
	kinds := []model.GenerationKind{model.GenerationLexical}
	if emb != nil {
		kinds = append(kinds, model.GenerationVector)
	}
	for _, kind := range kinds {
		prog.set("building " + string(kind) + " index")
		start := time.Now()
		expected := ""
		switch active, aerr := svc.ActiveEvidenceGeneration(ctx, auth, o.space, kind); {
		case aerr == nil:
			expected = active.ID
		case !errors.Is(aerr, model.ErrNotFound):
			return rec, aerr
		}
		gen, err := svc.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: o.space, Kind: kind, ExpectedActive: expected, ExpectedManifestSHA256: plan.SHA256})
		if err != nil {
			return rec, err
		}
		entry := generationEntry{Kind: kind, GenerationID: gen.ID, State: gen.State, Documents: gen.Documents, Vectors: gen.Vectors, ElapsedMS: time.Since(start).Milliseconds()}
		if kind == model.GenerationVector {
			entry.Usage = emb.snapshot()
		}
		rec.Generations = append(rec.Generations, entry)
	}
	return rec, nil
}

type searchOutput struct {
	Status   string         `json:"status"`
	Coverage searchCoverage `json:"coverage"`
	Hits     []searchHit    `json:"hits"`
}

type searchCoverage struct {
	Strategy         model.SearchStrategy `json:"strategy"`
	Routes           []searchRoute        `json:"routes"`
	Truncated        bool                 `json:"truncated"`
	TruncationReason string               `json:"truncation_reason,omitempty"`
}

type searchRoute struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type searchHit struct {
	Rank   int          `json:"rank"`
	Routes []string     `json:"routes"`
	Spans  []searchSpan `json:"spans"`
}

type searchSpan struct {
	model.SpanRef
	Role string `json:"role,omitempty"`
	Text string `json:"text,omitempty"`
}

func runEvidenceSearch(ctx context.Context, svc *minerva.Service, auth model.Auth, o commandOptions) (searchOutput, error) {
	res, err := svc.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: o.space, Query: o.query, MaxItems: o.maxItems, Strategy: model.SearchStrategy(o.strategy)})
	if err != nil {
		return searchOutput{}, err
	}
	out := searchOutput{Status: res.Status, Hits: []searchHit{}}
	out.Coverage = searchCoverage{Strategy: res.Coverage.Strategy, Routes: []searchRoute{}, Truncated: res.Coverage.Truncated, TruncationReason: res.Coverage.TruncationReason}
	for _, r := range res.Coverage.Routes {
		out.Coverage.Routes = append(out.Coverage.Routes, searchRoute{Name: r.Name, Status: r.Status, Detail: r.Detail})
	}
	for _, h := range res.Hits {
		hit := searchHit{Rank: h.Rank, Routes: h.Routes, Spans: []searchSpan{}}
		for _, sp := range h.Spans {
			s := searchSpan{SpanRef: sp}
			if o.quotes {
				q, err := svc.OpenSpan(ctx, auth, sp)
				if err != nil {
					return searchOutput{}, errors.New("cannot open a hit span for --quotes")
				}
				s.Role, s.Text = q.Role, q.Text
			}
			hit.Spans = append(hit.Spans, s)
		}
		out.Hits = append(out.Hits, hit)
	}
	return out, nil
}
