package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed"
	"aluna/minerva/embed/config"
	"aluna/minerva/model"
)

// loadEmbedder reads and validates the config, applies the privacy guard and builds the
// embedder. It performs no network call and never opens the data directory. purpose is
// "build" or "search" and only shapes the refusal text.
func loadEmbedder(path string, allowHosted bool, purpose string) (embed.Embedder, error) {
	cfg, err := config.Read(path)
	if err != nil {
		return nil, err
	}
	e, err := config.New(cfg, config.Options{AllowHosted: allowHosted})
	if errors.Is(err, config.ErrHosted) {
		what := "the query text"
		if purpose == "build" {
			what = "the archive text (conversation content)"
		}
		return nil, fmt.Errorf("embedding config targets a remote service and would send %s off this machine; pass --allow-hosted only if you accept that", what)
	}
	if err != nil {
		return nil, err
	}
	return e, nil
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

func (u *usageEmbedder) DocumentReusePolicy() string { return embed.DocumentReusePolicy(u.Embedder) }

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
	Schema string `json:"schema"`
	SHA256 string `json:"sha256"`
	Chunks int64  `json:"chunks"`
}

type generationEntry struct {
	Incremental   bool                 `json:"incremental,omitempty"`
	Unchanged     bool                 `json:"unchanged,omitempty"`
	ReusedVectors *int64               `json:"reused_vectors,omitempty"`
	Kind          model.GenerationKind `json:"kind"`
	GenerationID  string               `json:"generation_id"`
	State         string               `json:"state"`
	Documents     *int64               `json:"documents"`
	Vectors       *int64               `json:"vectors"`
	ElapsedMS     int64                `json:"elapsed_ms"`
	Usage         *usageReceipt        `json:"usage,omitempty"`
}

// phaseProgress prints phase transitions and a periodic elapsed line on stderr. It invents
// no totals. stop joins the ticker goroutine.
type phaseProgress struct {
	action  string
	mu      sync.Mutex
	w       io.Writer
	phase   string
	started time.Time
	done    chan struct{}
	stopped chan struct{}
}

func startPhaseProgress(w io.Writer, mode, action string) *phaseProgress {
	p := &phaseProgress{action: action, w: w, started: time.Now(), done: make(chan struct{}), stopped: make(chan struct{})}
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
	fmt.Fprintf(p.w, "minerva: %s: %s%s | %s\n", p.action, p.phase, suffix, time.Since(p.started).Round(time.Second))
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
	prog := startPhaseProgress(errOut, o.progress, "evidence")
	defer func() { prog.stop(err) }()
	rec.Space = o.space
	if !o.incremental {
		prog.set("planning chunk manifest")
		plan, err := svc.PlanEvidenceIndex(ctx, auth, o.space, model.ProjectionProfile{})
		if err != nil {
			return rec, err
		}
		rec.Manifest = manifestReceipt{Schema: plan.Schema, SHA256: plan.SHA256, Chunks: plan.Chunks}
	}
	kinds := []model.GenerationKind{model.GenerationLexical}
	if o.embeddingConfig != "" {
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
		gen, err := svc.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: o.space, Kind: kind, ExpectedActive: expected, Incremental: o.incremental, ExpectedManifestSHA256: rec.Manifest.SHA256})
		if err != nil {
			return rec, err
		}
		if rec.Manifest.SHA256 == "" {
			rec.Manifest = manifestReceipt{Schema: model.ChunkManifestStreamSchema, SHA256: gen.ManifestSHA256, Chunks: *gen.Documents}
		}
		entry := generationEntry{Incremental: gen.Incremental, Unchanged: gen.Unchanged, Kind: kind, GenerationID: gen.ID, State: gen.State, Documents: gen.Documents, Vectors: gen.Vectors, ElapsedMS: time.Since(start).Milliseconds()}
		if kind == model.GenerationVector {
			if emb != nil {
				entry.Usage = emb.snapshot()
			}
			entry.ReusedVectors = &gen.ReusedVectors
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
	return searchEvidence(ctx, svc, auth, model.SearchEvidenceRequest{SpaceID: o.space, Query: o.query, MaxItems: o.maxItems, Strategy: model.SearchStrategy(o.strategy)}, o.quotes)
}

func searchEvidence(ctx context.Context, svc *minerva.Service, auth model.Auth, req model.SearchEvidenceRequest, quotes bool) (searchOutput, error) {
	res, err := svc.SearchEvidence(ctx, auth, req)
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
			if quotes {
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
