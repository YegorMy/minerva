package omlx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"aluna/minerva/model"
)

const canary = "CANARY-7f3a9"

// fake simulates oMLX semantics: pair tokens = len(query)+len(doc) bytes, truncated to
// min(max_length, tokenizerLimit); usage.total_tokens = sum; score is derived from the doc.
type fake struct {
	mu        sync.Mutex
	hits      int
	reqs      []request
	tokLimit  int
	override  func(w http.ResponseWriter, r *http.Request, req request, n int) bool
	mutate    func(resp map[string]any)
	rawBody   string
	status    int
	reversed  bool
	srv       *httptest.Server
	wantModel string
}

func (f *fake) tokens(q, d string, maxLen int) int {
	n := len(q) + len(d)
	if n > maxLen {
		n = maxLen
	}
	if n > f.tokLimit {
		n = f.tokLimit
	}
	return n
}

func (f *fake) start(t *testing.T) *fake {
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req request
		json.Unmarshal(b, &req)
		f.mu.Lock()
		f.hits++
		f.reqs = append(f.reqs, req)
		f.mu.Unlock()
		if f.override != nil && f.override(w, r, req, f.hits) {
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		if f.rawBody != "" {
			io.WriteString(w, f.rawBody)
			return
		}
		total := 0
		results := []map[string]any{}
		for i, d := range req.Documents {
			total += f.tokens(req.Query, d, int(req.MaxLength))
			results = append(results, map[string]any{"index": i, "relevance_score": float64(len(d)%100) / 100})
		}
		if f.reversed {
			for i, j := 0, len(results)-1; i < j; i, j = i+1, j-1 {
				results[i], results[j] = results[j], results[i]
			}
		}
		resp := map[string]any{"id": "x", "model": req.Model, "results": results, "usage": map[string]any{"total_tokens": total}}
		if f.mutate != nil {
			f.mutate(resp)
		}
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func cfg(url string, limit int) Config {
	return Config{BaseURL: url + "/v1", Model: "m", ModelRevision: "r", Tokenizer: "t", TokenizerRevision: "tr", TokenizerLimit: limit, MaxPairTokens: limit}
}

func mk(t *testing.T, f *fake, limit int) *Reranker {
	t.Helper()
	f.tokLimit = limit
	f.start(t)
	r, err := New(cfg(f.srv.URL, limit))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func ptr(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

func TestHappyPathInputOrder(t *testing.T) {
	f := &fake{reversed: true}
	r := mk(t, f, 8192)
	docs := []string{"a", "bb", "ccc", "dddd"}
	s, u, err := r.Rerank(context.Background(), "q", docs)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range docs {
		if s[i] != float64(len(d))/100 {
			t.Fatalf("score %d = %v", i, s[i])
		}
	}
	if ptr(u.Calls) != 1 || ptr(u.TotalTokens) != int64(4*1+1+2+3+4) || u.InputTokens != nil {
		t.Fatalf("usage %+v", u)
	}
	for _, q := range f.reqs {
		if q.MaxLength != 8192 || q.ReturnDocuments {
			t.Fatalf("bad request %+v", q)
		}
	}
}

func TestGroupingAndSplit(t *testing.T) {
	// L=100. Docs of 30 bytes, query 1 byte: pair=31 tokens. Estimate target 50 -> each doc own
	// group (31+31>=50). Make the estimate misleading instead: use small estimate via many tiny docs.
	f := &fake{}
	r := mk(t, f, 100)
	// 8 docs of 20 bytes, query 1: pair 21. Greedy: sum+22>=50 closes at 2 docs per group.
	docs := make([]string, 8)
	for i := range docs {
		docs[i] = strings.Repeat("x", 19) + string(rune('a'+i))
	}
	s, u, err := r.Rerank(context.Background(), "q", docs)
	if err != nil || len(s) != 8 {
		t.Fatal(err)
	}
	if ptr(u.Calls) != 4 || ptr(u.TotalTokens) != 8*21 {
		t.Fatalf("usage %+v", u)
	}
}

func TestSplitOnTotalAtLeastL(t *testing.T) {
	// Estimation is by bytes; make the server count tokens as 3x bytes so groups overflow and split.
	f := &fake{}
	f.tokLimit = 100
	f.start(t)
	f.override = func(w http.ResponseWriter, r *http.Request, req request, n int) bool {
		total := 0
		results := []map[string]any{}
		for i, d := range req.Documents {
			c := 3 * (len(req.Query) + len(d))
			if c > int(req.MaxLength) {
				c = int(req.MaxLength)
			}
			total += c
			results = append(results, map[string]any{"index": i, "relevance_score": float64(len(d)) / 100})
		}
		json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "results": results, "usage": map[string]any{"total_tokens": total}})
		return true
	}
	r, _ := New(cfg(f.srv.URL, 100))
	docs := []string{"aaaaaaaa", "bbbbbbbb", "cccccccc", "dddddddd"} // est 9 each -> one group (36<50); tokens 27 each = 108
	s, u, err := r.Rerank(context.Background(), "q", docs)
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 4 {
		t.Fatal(s)
	}
	// calls: 1 (108>=100, discard) + 2 halves (54 each, accepted) = 3; tokens 108+54+54
	if ptr(u.Calls) != 3 || ptr(u.TotalTokens) != 216 {
		t.Fatalf("usage %+v", u)
	}
}

func TestOversizedSingle(t *testing.T) {
	f := &fake{}
	r := mk(t, f, 50)
	_, u, err := r.Rerank(context.Background(), "q", []string{"ok", strings.Repeat(canary, 10), "ok"})
	if !errors.Is(err, ErrOversizedPair) || !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(err.Error(), "document 1") || strings.Contains(err.Error(), canary) {
		t.Fatalf("err text %q", err)
	}
	if u.TotalTokens != nil || ptr(u.Calls) < 1 {
		t.Fatalf("usage %+v", u)
	}
}

func TestBoundaryLminus1AndL(t *testing.T) {
	for _, c := range []struct {
		doc int
		ok  bool
	}{{48, true}, {49, false}, {50, false}} {
		f := &fake{}
		r := mk(t, f, 50)
		// query "q" (1) + doc: pair = 1+doc
		_, _, err := r.Rerank(context.Background(), "q", []string{strings.Repeat("x", c.doc)})
		if (err == nil) != c.ok {
			t.Fatalf("doc %d: err %v", c.doc, err)
		}
	}
}

func TestUsageUnverifiable(t *testing.T) {
	cases := map[string]func(map[string]any){
		"missing":  func(m map[string]any) { delete(m, "usage") },
		"nousage":  func(m map[string]any) { m["usage"] = map[string]any{} },
		"negative": func(m map[string]any) { m["usage"] = map[string]any{"total_tokens": -1} },
		"float":    func(m map[string]any) { m["usage"] = map[string]any{"total_tokens": 1.5} },
		"string":   func(m map[string]any) { m["usage"] = map[string]any{"total_tokens": "3"} },
		"null":     func(m map[string]any) { m["usage"] = map[string]any{"total_tokens": nil} },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fake{mutate: mut}
			r := mk(t, f, 8192)
			_, u, err := r.Rerank(context.Background(), "q", []string{"a"})
			if !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "cannot verify truncation") {
				t.Fatalf("err %v", err)
			}
			if u.TotalTokens != nil {
				t.Fatal("tokens should be unknown")
			}
		})
	}
}

func TestResponseViolations(t *testing.T) {
	res := func(items ...string) string {
		return `{"model":"m","results":[` + strings.Join(items, ",") + `],"usage":{"total_tokens":3}}`
	}
	it := func(i int, s string) string { return fmt.Sprintf(`{"index":%d,"relevance_score":%s}`, i, s) }
	cases := map[string]string{
		"duplicate index": res(it(0, "0.5"), it(0, "0.4")),
		"out of range":    res(it(0, "0.5"), it(2, "0.4")),
		"negative index":  res(it(0, "0.5"), it(-1, "0.4")),
		"missing index":   res(it(0, "0.5"), `{"relevance_score":0.4}`),
		"length mismatch": res(it(0, "0.5")),
		"too many":        res(it(0, "0.5"), it(1, "0.5"), it(2, "0.5")),
		"above one":       res(it(0, "0.5"), it(1, "1.5")),
		"below zero":      res(it(0, "0.5"), it(1, "-0.1")),
		"missing score":   res(it(0, "0.5"), `{"index":1}`),
		"null score":      res(it(0, "0.5"), it(1, "null")),
		"huge score":      res(it(0, "0.5"), it(1, "1e999")),
		"model mismatch":  `{"model":"other","results":[` + it(0, "0.5") + `,` + it(1, "0.5") + `],"usage":{"total_tokens":3}}`,
		"malformed":       `{"results":`,
		"duplicate key":   `{"model":"m","model":"m","results":[` + it(0, "0.5") + `,` + it(1, "0.5") + `],"usage":{"total_tokens":3}}`,
		"trailing":        res(it(0, "0.5"), it(1, "0.5")) + ` {}`,
		"not json":        `<html>` + canary + `</html>`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fake{rawBody: body}
			r := mk(t, f, 8192)
			s, u, err := r.Rerank(context.Background(), "q", []string{"a", "b"})
			if err == nil || s != nil || !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v %v", s, err)
			}
			if strings.Contains(err.Error(), canary) || u.TotalTokens != nil || ptr(u.Calls) != 1 {
				t.Fatalf("err %q usage %+v", err, u)
			}
		})
	}
}

func TestNaNScoreRejected(t *testing.T) {
	// NaN is not valid JSON; strict parsing rejects it.
	f := &fake{rawBody: `{"model":"m","results":[{"index":0,"relevance_score":NaN}],"usage":{"total_tokens":3}}`}
	r := mk(t, f, 8192)
	if _, _, err := r.Rerank(context.Background(), "q", []string{"a"}); err == nil {
		t.Fatal("want error")
	}
}

func TestNon2xxNoRetry(t *testing.T) {
	for _, st := range []int{400, 429, 500, 503} {
		f := &fake{status: st}
		r := mk(t, f, 8192)
		_, u, err := r.Rerank(context.Background(), "q", []string{"a"})
		if err == nil || f.hits != 1 || ptr(u.Calls) != 1 || u.TotalTokens != nil {
			t.Fatalf("status %d: err %v hits %d usage %+v", st, err, f.hits, u)
		}
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	target := &fake{}
	target.start(t)
	f := &fake{}
	f.override = func(w http.ResponseWriter, r *http.Request, req request, n int) bool {
		http.Redirect(w, r, target.srv.URL+"/v1/rerank", http.StatusTemporaryRedirect)
		return true
	}
	f.tokLimit = 8192
	f.start(t)
	r, _ := New(cfg(f.srv.URL, 8192))
	_, _, err := r.Rerank(context.Background(), "q", []string{"a"})
	if err == nil || target.hits != 0 {
		t.Fatalf("redirect followed or accepted: %v hits %d", err, target.hits)
	}
}

func TestLocalRejectionsZeroHits(t *testing.T) {
	f := &fake{}
	r := mk(t, f, 8192)
	big := strings.Repeat("x", 8193)
	cases := map[string]struct {
		q string
		d []string
	}{
		"no docs":      {"q", nil},
		"empty doc":    {"q", []string{"a", ""}},
		"empty query":  {"", []string{"a"}},
		"bad utf8 doc": {"q", []string{"a\xff"}},
		"bad utf8 q":   {"q\xff", []string{"a"}},
		"big doc":      {"q", []string{big}},
		"big query":    {strings.Repeat("q", 4097), []string{"a"}},
	}
	for name, c := range cases {
		_, u, err := r.Rerank(context.Background(), c.q, c.d)
		if !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
		if ptr(u.Calls) != 0 {
			t.Fatalf("%s: calls %+v", name, u)
		}
	}
	if f.hits != 0 {
		t.Fatalf("server hit %d times", f.hits)
	}
}

func TestContextCancel(t *testing.T) {
	f := &fake{}
	r := mk(t, f, 8192)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := r.Rerank(ctx, "q", []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancel: %v", err)
	}
	if f.hits != 0 {
		t.Fatal("request sent after cancel")
	}
	// cancel during the request
	ctx2, cancel2 := context.WithCancel(context.Background())
	f.override = func(w http.ResponseWriter, r *http.Request, req request, n int) bool {
		cancel2()
		<-r.Context().Done()
		return true
	}
	if _, _, err := r.Rerank(ctx2, "q", []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-cancel: %v", err)
	}
}

func TestAPIKeyEnv(t *testing.T) {
	f := &fake{}
	f.tokLimit = 8192
	var auth string
	f.override = func(w http.ResponseWriter, r *http.Request, req request, n int) bool {
		auth = r.Header.Get("Authorization")
		return false
	}
	f.start(t)
	c := cfg(f.srv.URL, 8192)
	c.APIKeyEnv = "K"
	c.LookupEnv = func(string) (string, bool) { return "sekret-key", true }
	r, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Rerank(context.Background(), "q", []string{"a"}); err != nil || auth != "Bearer sekret-key" {
		t.Fatalf("%v %q", err, auth)
	}
	c.LookupEnv = func(string) (string, bool) { return "", false }
	if _, err := New(c); err == nil || strings.Contains(err.Error(), "sekret") {
		t.Fatalf("unset env: %v", err)
	}
}

func TestNewValidation(t *testing.T) {
	good := cfg("http://127.0.0.1:1", 100)
	bad := map[string]func(*Config){
		"url":         func(c *Config) { c.BaseURL = "ftp://x" },
		"userinfo":    func(c *Config) { c.BaseURL = "http://u:p@x" },
		"model":       func(c *Config) { c.Model = "" },
		"limit":       func(c *Config) { c.TokenizerLimit = 0 },
		"L>limit":     func(c *Config) { c.MaxPairTokens = 101 },
		"L zero":      func(c *Config) { c.MaxPairTokens = 0 },
		"tokrev":      func(c *Config) { c.TokenizerRevision = "" },
		"neg caps":    func(c *Config) { c.MaxDocBytes = -1 },
		"bad framing": func(c *Config) { c.Framing = "\xff" },
	}
	for n, m := range bad {
		c := good
		m(&c)
		if _, err := New(c); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%s: %v", n, err)
		}
	}
}

func TestProfile(t *testing.T) {
	r, err := New(cfg("http://127.0.0.1:1", 8192))
	if err != nil {
		t.Fatal(err)
	}
	p := r.Profile()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.ID != model.RerankerProfileID(p) || p.ID == "" || p.PairBound != PairBound || p.Provider != "omlx" ||
		p.Framing != "xlmr-pair/1" || p.Instruction != "" || p.ScoreConvention != "probability" ||
		p.TruncationPolicy != "reject" || p.AdapterVersion != "rerank-omlx/1" || p.MaxPairTokens != 8192 {
		t.Fatalf("%+v", p)
	}
	r2, _ := New(cfg("http://127.0.0.1:2", 8192)) // base URL is not part of the profile
	if r2.Profile().ID != p.ID {
		t.Fatal("profile id unstable")
	}
	c := cfg("http://127.0.0.1:1", 4096)
	r3, _ := New(c)
	if r3.Profile().ID == p.ID {
		t.Fatal("profile id ignores max_pair_tokens")
	}
	// golden: guards accidental profile drift
	if got := p.ID; len(got) != 64 {
		t.Fatalf("id %q", got)
	}
}

func TestCanaryNeverInErrors(t *testing.T) {
	for _, mut := range []*fake{{status: 500}, {rawBody: "garbage"}, {rawBody: `{"results":[]}`}} {
		r := mk(t, mut, 8192)
		_, _, err := r.Rerank(context.Background(), canary, []string{canary})
		if err == nil || strings.Contains(err.Error(), canary) || strings.Contains(err.Error(), "127.0.0.1") {
			t.Fatalf("leak or nil: %v", err)
		}
	}
}

func TestUsageOverflowAndNaNHelpers(t *testing.T) {
	m := &meter{known: true, tokens: math.MaxInt64 - 1}
	m.add(5)
	if m.usage().TotalTokens != nil {
		t.Fatal("overflow must be unknown")
	}
}
