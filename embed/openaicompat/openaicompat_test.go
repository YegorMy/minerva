package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva/embed"
	"aluna/minerva/model"
)

var _ embed.Embedder = (*Embedder)(nil)

const dims = 3

func cfg(url string) Config {
	return Config{
		BaseURL: url + "/v1", Provider: "omlx", Model: "bge-m3-mlx-fp16", ModelRevision: "rev-1",
		Dimensions: dims, Normalized: true, Tokenizer: "xlmr", MaxTokens: 8192,
		QueryPrep: "q: ", DocumentPrep: "d: ", MaxInputRunes: 20, RetryBaseDelay: time.Millisecond,
	}
}

// echoServer returns a vector [len(text),0,0] per input, honouring order, with reversed index order.
type echoServer struct {
	*httptest.Server
	hits   atomic.Int64
	mu     sync.Mutex
	bodies [][]string
	hdr    []http.Header
	raw    []map[string]json.RawMessage
}

func newEcho(t *testing.T, tokens bool) *echoServer {
	s := &echoServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Error(err)
		}
		var in []string
		json.Unmarshal(fields["input"], &in)
		s.mu.Lock()
		s.bodies = append(s.bodies, in)
		s.hdr = append(s.hdr, r.Header.Clone())
		s.raw = append(s.raw, fields)
		s.mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" {
			t.Errorf("bad request %s %s", r.Method, r.URL.Path)
		}
		var data []string
		for i := len(in) - 1; i >= 0; i-- {
			data = append(data, fmt.Sprintf(`{"index":%d,"embedding":[%d,0,0]}`, i, len([]rune(in[i]))))
		}
		u := ""
		if tokens {
			u = fmt.Sprintf(`,"usage":{"prompt_tokens":%d,"total_tokens":%d}`, len(in), len(in)+100)
		}
		fmt.Fprintf(w, `{"data":[%s],"model":"bge-m3-mlx-fp16"%s}`, strings.Join(data, ","), u)
	}))
	t.Cleanup(s.Close)
	return s
}

func must(t *testing.T, c Config) *Embedder {
	t.Helper()
	e, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestRequestShapeAndOrder(t *testing.T) {
	s := newEcho(t, true)
	e := must(t, cfg(s.URL))
	vecs, u, err := e.Embed(context.Background(), embed.KindQuery, []string{"a", "bb", "ccc"})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range vecs {
		if v[0] != float32(i+1) {
			t.Fatalf("vector %d out of order: %v", i, v)
		}
	}
	if *u.Calls != 1 || *u.InputTokens != 3 {
		t.Fatalf("usage %d %d", *u.Calls, *u.InputTokens)
	}
	f := s.raw[0]
	if len(f) != 3 || string(f["model"]) != `"bge-m3-mlx-fp16"` || string(f["encoding_format"]) != `"float"` {
		t.Fatalf("fields %v", f)
	}
	if _, ok := f["truncation"]; ok {
		t.Fatal("truncation must not be sent")
	}
	if _, ok := f["dimensions"]; ok {
		t.Fatal("dimensions must not be sent")
	}
	if s.hdr[0].Get("Authorization") != "" || s.hdr[0].Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", s.hdr[0])
	}
	if strings.Join(s.bodies[0], "|") != "a|bb|ccc" {
		t.Fatalf("prefix or change applied: %v", s.bodies[0])
	}
}

func TestAuthorizationOnlyWhenConfigured(t *testing.T) {
	s := newEcho(t, true)
	c := cfg(s.URL)
	c.APIKeyEnv = "MY_KEY"
	c.LookupEnv = func(k string) (string, bool) { return "sekret", k == "MY_KEY" }
	e := must(t, c)
	if _, _, err := e.Embed(context.Background(), embed.KindDocument, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if s.hdr[0].Get("Authorization") != "Bearer sekret" {
		t.Fatalf("auth %q", s.hdr[0].Get("Authorization"))
	}
}

func TestNewValidation(t *testing.T) {
	base := cfg("http://x")
	mut := map[string]func(*Config){
		"url":      func(c *Config) { c.BaseURL = "ftp://x" },
		"userinfo": func(c *Config) { c.BaseURL = "http://u:p@x/v1" },
		"provider": func(c *Config) { c.Provider = "" },
		"model":    func(c *Config) { c.Model = "" },
		"revision": func(c *Config) { c.ModelRevision = "" },
		"dims":     func(c *Config) { c.Dimensions = 0 },
		"tok":      func(c *Config) { c.Tokenizer = "" },
		"maxtok":   func(c *Config) { c.MaxTokens = 0 },
		"runes":    func(c *Config) { c.MaxInputRunes = 0 },
		"neg":      func(c *Config) { c.MaxBatchBytes = -1 },
	}
	for name, f := range mut {
		c := base
		f(&c)
		if _, err := New(c); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestMissingKeyEnvNamesVariableOnly(t *testing.T) {
	c := cfg("http://x")
	c.APIKeyEnv = "OMLX_KEY_VAR"
	c.LookupEnv = func(string) (string, bool) { return "", true }
	_, err := New(c)
	if !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "OMLX_KEY_VAR") {
		t.Fatalf("%v", err)
	}
	c.LookupEnv = func(string) (string, bool) { return "", false }
	if _, err = New(c); err == nil {
		t.Fatal("unset must fail")
	}
}

func TestProfile(t *testing.T) {
	e := must(t, cfg("http://x"))
	p := e.Profile()
	if p.ID == "" || p.ID != model.EmbeddingProfileID(p) || p.Validate() != nil {
		t.Fatalf("%+v", p)
	}
	want := model.EmbeddingProfile{Provider: "omlx", Model: "bge-m3-mlx-fp16", ModelRevision: "rev-1", Dimensions: dims, Metric: "cosine",
		Normalized: true, QueryPrep: "q: ", DocumentPrep: "d: ", Tokenizer: "xlmr", MaxTokens: 8192}
	want.ID = p.ID
	if p != want {
		t.Fatalf("%+v", p)
	}
	if must(t, cfg("http://y")).Profile().ID != p.ID {
		t.Fatal("base URL must not affect the profile")
	}
	c := cfg("http://x")
	c.ModelRevision = "rev-2"
	if must(t, c).Profile().ID == p.ID {
		t.Fatal("revision must change the ID")
	}
}

func TestInputRejectedBeforeRequest(t *testing.T) {
	s := newEcho(t, true)
	e := must(t, cfg(s.URL))
	cases := map[string][]string{
		"long":    {"ok", strings.Repeat("я", 21)},
		"empty":   {"ok", ""},
		"badutf8": {"ok", "a\xffb"},
	}
	for name, texts := range cases {
		if _, _, err := e.Embed(context.Background(), embed.KindDocument, texts); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := e.Embed(context.Background(), "other", []string{"a"}); !errors.Is(err, model.ErrInvalid) {
		t.Error(err)
	}
	if _, _, err := e.Embed(context.Background(), embed.KindQuery, []string{strings.Repeat("я", 20)}); err != nil {
		t.Fatalf("exactly at limit must pass: %v", err)
	}
	if s.hits.Load() != 1 {
		t.Fatalf("hits %d", s.hits.Load())
	}
}

func TestInvalidInputErrorNamesIndexOnly(t *testing.T) {
	e := must(t, cfg("http://x"))
	_, _, err := e.Embed(context.Background(), embed.KindQuery, []string{"fine", "TOPSECRETTEXT-" + strings.Repeat("z", 30)})
	if err == nil || strings.Contains(err.Error(), "TOPSECRET") || !strings.Contains(err.Error(), "1") {
		t.Fatalf("%v", err)
	}
}

func TestZeroTexts(t *testing.T) {
	s := newEcho(t, true)
	e := must(t, cfg(s.URL))
	vecs, u, err := e.Embed(context.Background(), embed.KindQuery, nil)
	if err != nil || len(vecs) != 0 || *u.Calls != 0 || *u.InputTokens != 0 || s.hits.Load() != 0 {
		t.Fatalf("%v %v %v", vecs, u, err)
	}
}

func TestBatchingByCountAndBytes(t *testing.T) {
	s := newEcho(t, true)
	c := cfg(s.URL)
	c.MaxBatchInputs = 2
	e := must(t, c)
	_, u, err := e.Embed(context.Background(), embed.KindDocument, []string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.bodies) != 3 || *u.Calls != 3 || *u.InputTokens != 5 {
		t.Fatalf("%v %d %d", s.bodies, *u.Calls, *u.InputTokens)
	}
	var flat []string
	for _, b := range s.bodies {
		flat = append(flat, b...)
	}
	if strings.Join(flat, "") != "abcde" {
		t.Fatal(flat)
	}

	s2 := newEcho(t, true)
	c = cfg(s2.URL)
	c.MaxBatchBytes = 6
	e = must(t, c)
	// 4+4 > 6 so "1234" is alone; "5678"+"ab" = 6 fits; "c" would make 7.
	vecs, _, err := e.Embed(context.Background(), embed.KindDocument, []string{"1234", "5678", "ab", "c", "defghijkl"})
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(s2.bodies)
	if got != "[[1234] [5678 ab] [c] [defghijkl]]" {
		t.Fatal(got)
	}
	if len(vecs) != 5 || vecs[4][0] != 9 {
		t.Fatal(vecs)
	}
}

func serve(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	var n atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s, &n
}

func TestBadResponsesFailClosed(t *testing.T) {
	cases := map[string]string{
		"dims":      `{"data":[{"index":0,"embedding":[1,2]}]}`,
		"overflow":  `{"data":[{"index":0,"embedding":[1,2,1e39]}]}`,
		"nan":       `{"data":[{"index":0,"embedding":[1,2,NaN]}]}`,
		"dupe":      `{"data":[{"index":0,"embedding":[1,2,3]},{"index":0,"embedding":[1,2,3]}]}`,
		"range":     `{"data":[{"index":0,"embedding":[1,2,3]},{"index":2,"embedding":[1,2,3]}]}`,
		"noindex":   `{"data":[{"embedding":[1,2,3]},{"embedding":[1,2,3]}]}`,
		"count":     `{"data":[{"index":0,"embedding":[1,2,3]}]}`,
		"model":     `{"model":"other","data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}]}`,
		"malformed": `{"data":`,
		"negtok":    `{"data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}],"usage":{"prompt_tokens":-1}}`,
	}
	for name, body := range cases {
		s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
		e := must(t, cfg(s.URL))
		_, _, err := e.Embed(context.Background(), embed.KindQuery, []string{"a", "b"})
		if !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestMissingUsageIsNil(t *testing.T) {
	s := newEcho(t, false)
	e := must(t, cfg(s.URL))
	_, u, err := e.Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err != nil || u.InputTokens != nil || *u.Calls != 1 {
		t.Fatalf("%v %+v", err, u)
	}
	// total_tokens fallback, and one unknown batch makes the sum unknown.
	var n atomic.Int64
	s2, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"total_tokens":7}}`)
			return
		}
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}]}`)
	})
	c := cfg(s2.URL)
	c.MaxBatchInputs = 1
	e = must(t, c)
	_, u, err = e.Embed(context.Background(), embed.KindQuery, []string{"a", "b"})
	if err != nil || u.InputTokens != nil || *u.Calls != 2 {
		t.Fatalf("%v %+v", err, u)
	}
	n.Store(0)
	c.MaxBatchInputs = 10
	e = must(t, c)
	_, u, err = e.Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err != nil || u.InputTokens == nil || *u.InputTokens != 7 {
		t.Fatalf("%v %+v", err, u)
	}
}

func TestRetryAfterThenSuccess(t *testing.T) {
	var n atomic.Int64
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":1}}`)
	})
	e := must(t, cfg(s.URL))
	_, u, err := e.Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err != nil || n.Load() != 2 || *u.Calls != 2 || u.InputTokens != nil {
		t.Fatalf("%v %d", err, n.Load())
	}
}

func TestRetryExhaustionAndNoRetryOn400(t *testing.T) {
	s, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		io.WriteString(w, "BODYSECRET")
	})
	e := must(t, cfg(s.URL))
	_, u, err := e.Embed(context.Background(), embed.KindQuery, []string{"TEXTSECRET"})
	if err == nil || n.Load() != 3 || !strings.Contains(err.Error(), "HTTP 503") || strings.Contains(err.Error(), "SECRET") || *u.Calls != 3 || u.InputTokens != nil {
		t.Fatalf("%v %d", err, n.Load())
	}
	s2, n2 := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, "BODYSECRET")
	})
	e = must(t, cfg(s2.URL))
	_, _, err = e.Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err == nil || n2.Load() != 1 || !strings.Contains(err.Error(), "HTTP 400") || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("%v %d", err, n2.Load())
	}
}

func TestNetworkErrorRetriedWithoutLeakingURL(t *testing.T) {
	s, _ := serve(t, func(http.ResponseWriter, *http.Request) {})
	url := s.URL
	s.Close()
	e := must(t, cfg(url))
	_, _, err := e.Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err == nil || strings.Contains(err.Error(), "127.0.0.1") || !strings.Contains(err.Error(), "attempts: 3") {
		t.Fatal(err)
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var targetHits atomic.Int64
	var gotAuth atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
	}))
	defer target.Close()
	s, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
	})
	c := cfg(s.URL)
	c.APIKeyEnv = "K"
	c.LookupEnv = func(string) (string, bool) { return "sekret", true }
	e := must(t, c)
	_, _, err := e.Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 307") || targetHits.Load() != 0 || n.Load() != 1 {
		t.Fatalf("%v %d %d", err, targetHits.Load(), n.Load())
	}
}

func TestRedirectNotFollowedWithCustomClient(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed") }))
	defer target.Close()
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) })
	c := cfg(s.URL)
	c.HTTPClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	if _, _, err := must(t, c).Embed(context.Background(), embed.KindQuery, []string{"a"}); err == nil {
		t.Fatal("want error")
	}
}

func TestCancelDuringBackoff(t *testing.T) {
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(503)
	})
	e := must(t, cfg(s.URL))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	start := time.Now()
	_, _, err := e.Embed(ctx, embed.KindQuery, []string{"a"})
	if err != ctx.Err() || !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Fatalf("%v", err)
	}
	if _, _, err := e.Embed(ctx, embed.KindQuery, []string{"a"}); err != context.Canceled {
		t.Fatal(err)
	}
}

func TestDeadlineReturnsCtxErr(t *testing.T) {
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() })
	e := must(t, cfg(s.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, _, err := e.Embed(ctx, embed.KindQuery, []string{"a"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestConcurrentUse(t *testing.T) {
	s := newEcho(t, true)
	e := must(t, cfg(s.URL))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := e.Embed(context.Background(), embed.KindQuery, []string{"a", "bb"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// tokServer reports usage.prompt_tokens as the sum of min(8, rune count) per
// input, imitating post-truncation counting with a limit of 8 tokens per text.
func tokServer(t *testing.T) (*httptest.Server, *[][]string, *sync.Mutex) {
	var mu sync.Mutex
	var reqs [][]string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req.Input)
		mu.Unlock()
		var data []string
		total := 0
		for i := len(req.Input) - 1; i >= 0; i-- {
			n := len([]rune(req.Input[i]))
			data = append(data, fmt.Sprintf(`{"index":%d,"embedding":[%d,0,0]}`, i, n))
		}
		for _, in := range req.Input {
			total += min(8, len([]rune(in)))
		}
		fmt.Fprintf(w, `{"data":[%s],"usage":{"prompt_tokens":%d}}`, strings.Join(data, ","), total)
	}))
	t.Cleanup(s.Close)
	return s, &reqs, &mu
}

func TestTruncationBatchUnderLimitAccepted(t *testing.T) {
	s, reqs, _ := tokServer(t)
	c := cfg(s.URL)
	c.TruncationTokens = 8
	c.MaxInputRunes = 100
	vecs, u, err := must(t, c).Embed(context.Background(), embed.KindDocument, []string{"a", "bb", "ccc"})
	if err != nil || len(*reqs) != 1 || *u.Calls != 1 || *u.InputTokens != 6 || vecs[2][0] != 3 {
		t.Fatalf("%v %v", err, *reqs)
	}
}

func TestTruncationFallbackToSingles(t *testing.T) {
	s, reqs, _ := tokServer(t)
	c := cfg(s.URL)
	c.TruncationTokens = 8
	c.MaxInputRunes = 100
	// batch total 5+3 = 8 >= 8 triggers fallback; each single is < 8.
	vecs, u, err := must(t, c).Embed(context.Background(), embed.KindDocument, []string{"aaaaa", "bbb"})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(*reqs) != "[[aaaaa bbb] [aaaaa] [bbb]]" || *u.Calls != 3 || *u.InputTokens != 8+5+3 {
		t.Fatalf("%v %d %d", *reqs, *u.Calls, *u.InputTokens)
	}
	if len(vecs) != 2 || vecs[0][0] != 5 || vecs[1][0] != 3 {
		t.Fatal(vecs)
	}
}

func TestTruncationSingleOverLimitRejected(t *testing.T) {
	s, reqs, _ := tokServer(t)
	c := cfg(s.URL)
	c.TruncationTokens = 8
	c.MaxInputRunes = 100
	// Batch of 3 hits the limit, fallback reaches the long text at index 1.
	_, u, err := must(t, c).Embed(context.Background(), embed.KindDocument, []string{"aa", "SECRETLONGTEXT", "b"})
	if !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "input 1 may exceed") || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("%v", err)
	}
	if u.InputTokens != nil || *u.Calls != 3 || len(*reqs) != 3 {
		t.Fatalf("%+v %v", u, *reqs)
	}
	// A lone over-limit text is rejected directly, with its global index.
	_, _, err = must(t, c).Embed(context.Background(), embed.KindDocument, []string{"x", "SECRETLONGTEXT"})
	if err == nil || !strings.Contains(err.Error(), "input 1 may exceed") {
		t.Fatalf("%v", err)
	}
	c.MaxBatchInputs = 1
	_, _, err = must(t, c).Embed(context.Background(), embed.KindDocument, []string{"x", "SECRETLONGTEXT"})
	if err == nil || !strings.Contains(err.Error(), "input 1 may exceed") {
		t.Fatalf("%v", err)
	}
}

func TestTruncationRequiresUsage(t *testing.T) {
	s := newEcho(t, false)
	c := cfg(s.URL)
	c.TruncationTokens = 8192
	_, _, err := must(t, c).Embed(context.Background(), embed.KindQuery, []string{"a"})
	if !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "cannot verify truncation") {
		t.Fatalf("%v", err)
	}
	// Singleton re-request without usage fails the same way.
	var n atomic.Int64
	s2, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}],"usage":{"prompt_tokens":9000}}`)
			return
		}
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}]}`)
	})
	_, _, err = must(t, func() Config { c := cfg(s2.URL); c.TruncationTokens = 8192; return c }()).Embed(context.Background(), embed.KindQuery, []string{"a", "b"})
	if err == nil || !strings.Contains(err.Error(), "cannot verify truncation") {
		t.Fatalf("%v", err)
	}
	// Check off: allowed, InputTokens nil.
	c.TruncationTokens = 0
	_, u, err := must(t, c).Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err != nil || u.InputTokens != nil {
		t.Fatalf("%v %+v", err, u)
	}
}

func TestTruncationNegativeConfigAndNegativeTokens(t *testing.T) {
	c := cfg("http://x")
	c.TruncationTokens = -1
	if _, err := New(c); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":-5}}`)
	})
	c = cfg(s.URL)
	c.TruncationTokens = 8192
	if _, _, err := must(t, c).Embed(context.Background(), embed.KindQuery, []string{"a"}); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestTokenSumOverflowIsUnknown(t *testing.T) {
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"prompt_tokens":9223372036854775807}}`)
	})
	c := cfg(s.URL)
	c.MaxBatchInputs = 1
	vecs, u, err := must(t, c).Embed(context.Background(), embed.KindQuery, []string{"a", "b"})
	if err != nil || len(vecs) != 2 || u.InputTokens != nil || *u.Calls != 2 {
		t.Fatalf("%v %+v", err, u)
	}
}

func TestDefaultBatchBytes(t *testing.T) {
	if must(t, cfg("http://x")).maxBytes != 16<<10 {
		t.Fatal("default MaxBatchBytes must be 16 KiB")
	}
}

func TestNullCoordinateRejected(t *testing.T) {
	for name, body := range map[string]string{
		"null": `{"data":[{"index":0,"embedding":[null,1,2]}]}`,
		"tail": `{"data":[{"index":0,"embedding":[1,2,null]}]}`,
	} {
		s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
		if _, _, err := must(t, cfg(s.URL)).Embed(context.Background(), embed.KindQuery, []string{"a"}); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"index":0,"embedding":[0,0,1]}]}`)
	})
	vecs, _, err := must(t, cfg(s.URL)).Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err != nil || vecs[0][0] != 0 || vecs[0][2] != 1 {
		t.Fatalf("numeric zero must stay valid: %v", err)
	}
}

func TestCallsCountAttempts(t *testing.T) {
	var n atomic.Int64
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"total_tokens":4,"prompt_tokens":4}}`)
	})
	_, u, err := must(t, cfg(s.URL)).Embed(context.Background(), embed.KindQuery, []string{"a"})
	if err != nil || *u.Calls != 2 || u.InputTokens != nil {
		t.Fatalf("503 then 200: %v %+v", err, u)
	}
	// A parse failure is one attempt and an error with unknown tokens.
	s2, n2 := serve(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"data":[`) })
	_, u, err = must(t, cfg(s2.URL)).Embed(context.Background(), embed.KindQuery, []string{"a"})
	if !errors.Is(err, model.ErrInvalid) || *u.Calls != n2.Load() || *u.Calls != 1 || u.InputTokens != nil {
		t.Fatalf("parse failure: %v %+v", err, u)
	}
	// Earlier successful batches still count when a later one fails.
	var n3 atomic.Int64
	s3, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n3.Add(1) == 1 {
			io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"total_tokens":4,"prompt_tokens":4}}`)
			return
		}
		w.WriteHeader(400)
	})
	c := cfg(s3.URL)
	c.MaxBatchInputs = 1
	_, u, err = must(t, c).Embed(context.Background(), embed.KindQuery, []string{"a", "b"})
	if err == nil || *u.Calls != 2 || u.InputTokens != nil {
		t.Fatalf("later failure: %v %+v", err, u)
	}
}

// numServer answers each numeric input "n" with the vector [n,0,0] and records the
// maximum number of requests in flight. The first request to see a second one in flight
// opens the gate; until then requests wait (bounded), so overlap is deterministic.
func numServer(t *testing.T, failOn string, gated bool) (*httptest.Server, *atomic.Int64) {
	var cur, peak atomic.Int64
	var gate sync.Once
	open := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cur.Add(1)
		defer cur.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n >= 2 {
			gate.Do(func() { close(open) })
		}
		if gated {
			select {
			case <-open:
			case <-time.After(5 * time.Second):
				t.Error("requests never overlapped")
			}
		}
		var req request
		json.NewDecoder(r.Body).Decode(&req)
		var data []string
		for i, in := range req.Input {
			if in == failOn {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			v, _ := strconv.Atoi(in)
			data = append(data, fmt.Sprintf(`{"index":%d,"embedding":[%d,0,0]}`, i, v))
		}
		time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)
		fmt.Fprintf(w, `{"data":[%s],"model":"bge-m3-mlx-fp16","usage":{"prompt_tokens":%d}}`, strings.Join(data, ","), len(req.Input))
	}))
	t.Cleanup(s.Close)
	return s, &peak
}

func numTexts(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = strconv.Itoa(i)
	}
	return out
}

func TestConcurrentEmbedKeepsOrderAndAccounting(t *testing.T) {
	for _, tc := range []struct{ conc int }{{0}, {1}, {4}} {
		s, peak := numServer(t, "", tc.conc > 1)
		c := cfg(s.URL)
		c.MaxBatchInputs = 2
		c.Concurrency = tc.conc
		vecs, u, err := must(t, c).Embed(context.Background(), embed.KindDocument, numTexts(40))
		if err != nil || len(vecs) != 40 {
			t.Fatalf("conc %d: %v %d", tc.conc, err, len(vecs))
		}
		for i, v := range vecs {
			if v[0] != float32(i) {
				t.Fatalf("conc %d: vector %d out of order: %v", tc.conc, i, v)
			}
		}
		if *u.Calls != 20 || u.InputTokens == nil || *u.InputTokens != 40 {
			t.Fatalf("conc %d: usage %+v", tc.conc, u)
		}
		if got := peak.Load(); got > int64(max(tc.conc, 1)) || (tc.conc > 1 && got < 2) {
			t.Fatalf("conc %d: peak in flight %d", tc.conc, got)
		}
	}
}

func TestConcurrentEmbedErrorStops(t *testing.T) {
	s, _ := numServer(t, "9", true)
	c := cfg(s.URL)
	c.MaxBatchInputs = 2
	c.Concurrency = 4
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vecs, u, err := must(t, c).Embed(ctx, embed.KindDocument, numTexts(40))
	if err == nil || vecs != nil || ctx.Err() != nil || u.InputTokens != nil {
		t.Fatalf("%v %v %+v", err, ctx.Err(), u)
	}
}

func TestConcurrencyValidationAndProfile(t *testing.T) {
	for _, n := range []int{-1, 17} {
		c := cfg("http://x")
		c.Concurrency = n
		if _, err := New(c); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%d: %v", n, err)
		}
	}
	c := cfg("http://x")
	c.Concurrency = 16
	if must(t, c).Profile().ID != must(t, cfg("http://x")).Profile().ID {
		t.Fatal("concurrency must not change the profile ID")
	}
}

type cancelOnClose struct {
	io.Reader
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error { b.cancel(); return nil }

type cancelTrip struct{ cancel context.CancelFunc }

func (c cancelTrip) RoundTrip(*http.Request) (*http.Response, error) {
	body := `{"data":[{"index":0,"embedding":[1,0,0]}],"model":"bge-m3-mlx-fp16"}`
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: cancelOnClose{strings.NewReader(body), c.cancel}}, nil
}

// A caller cancellation that lands between batches must fail Embed, never return short vectors.
func TestCancelBetweenBatchesIsAnError(t *testing.T) {
	for _, conc := range []int{1, 4} {
		ctx, cancel := context.WithCancel(context.Background())
		c := cfg("http://x")
		c.MaxBatchInputs = 1
		c.Concurrency = conc
		c.HTTPClient = &http.Client{Transport: cancelTrip{cancel}}
		vecs, u, err := must(t, c).Embed(ctx, embed.KindDocument, []string{"a", "b"})
		cancel()
		if vecs != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("conc %d: %v %v", conc, vecs, err)
		}
		if conc == 1 && *u.Calls != 1 {
			t.Fatalf("calls %d", *u.Calls)
		}
	}
}
