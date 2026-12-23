package voyage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
)

var _ embed.Embedder = (*Embedder)(nil)

const dims = 3

func cfg(url string) Config {
	return Config{
		BaseURL: url + "/v1", Model: "voyage-4", Dimensions: dims, MaxInputRunes: 20, RetryBaseDelay: time.Millisecond,
		LookupEnv: func(k string) (string, bool) { return "sekret", k == "VOYAGE_API_KEY" },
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
			u = fmt.Sprintf(`,"usage":{"total_tokens":%d}`, len(in))
		}
		fmt.Fprintf(w, `{"data":[%s],"model":"voyage-4"%s}`, strings.Join(data, ","), u)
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
	want := map[string]string{"model": `"voyage-4"`, "input_type": `"query"`, "truncation": `false`, "output_dimension": `3`, "output_dtype": `"float"`}
	if len(f) != len(want)+1 {
		t.Fatalf("fields %v", f)
	}
	for k, v := range want {
		if string(f[k]) != v {
			t.Fatalf("%s = %s", k, f[k])
		}
	}
	if s.hdr[0].Get("Authorization") != "Bearer sekret" || s.hdr[0].Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", s.hdr[0])
	}
	if strings.Join(s.bodies[0], "|") != "a|bb|ccc" {
		t.Fatalf("text changed: %v", s.bodies[0])
	}
	if _, _, err := e.Embed(context.Background(), embed.KindDocument, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if string(s.raw[1]["input_type"]) != `"document"` {
		t.Fatalf("input_type %s", s.raw[1]["input_type"])
	}
}

func TestCustomKeyEnv(t *testing.T) {
	s := newEcho(t, true)
	c := cfg(s.URL)
	c.APIKeyEnv = "MY_KEY"
	c.LookupEnv = func(k string) (string, bool) { return " other\n", k == "MY_KEY" }
	e := must(t, c)
	if _, _, err := e.Embed(context.Background(), embed.KindDocument, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if s.hdr[0].Get("Authorization") != "Bearer other" {
		t.Fatalf("auth %q", s.hdr[0].Get("Authorization"))
	}
}

func TestDefaults(t *testing.T) {
	c := cfg("")
	c.BaseURL = ""
	c.MaxInputRunes = 0
	e := must(t, c)
	if e.endpoint != "https://api.voyageai.com/v1/embeddings" || e.maxInputs != 128 || e.maxBytes != 512<<10 || e.maxRunes != 32000 || e.maxRetries != 3 || e.timeout != time.Minute {
		t.Fatalf("%+v", e)
	}
}

func TestNewValidation(t *testing.T) {
	base := cfg("http://x")
	mut := map[string]func(*Config){
		"url":      func(c *Config) { c.BaseURL = "ftp://x" },
		"userinfo": func(c *Config) { c.BaseURL = "http://u:p@x/v1" },
		"model":    func(c *Config) { c.Model = "" },
		"dims":     func(c *Config) { c.Dimensions = 0 },
		"neg":      func(c *Config) { c.MaxBatchBytes = -1 },
		"batch":    func(c *Config) { c.MaxBatchInputs = 1001 },
	}
	for name, f := range mut {
		c := base
		f(&c)
		if _, err := New(c); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	c := base
	c.MaxBatchInputs = 1000
	must(t, c)
}

func TestMissingKeyEnvNamesVariableOnly(t *testing.T) {
	c := cfg("http://x")
	c.LookupEnv = func(string) (string, bool) { return "", true }
	_, err := New(c)
	if !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "VOYAGE_API_KEY") {
		t.Fatalf("%v", err)
	}
	c.APIKeyEnv = "CUSTOM_VAR"
	c.LookupEnv = func(string) (string, bool) { return "  ", true }
	if _, err = New(c); err == nil || !strings.Contains(err.Error(), "CUSTOM_VAR") {
		t.Fatalf("blank must fail: %v", err)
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
	want := model.EmbeddingProfile{Provider: "voyage", Model: "voyage-4", ModelRevision: "upstream-unpinned", Dimensions: dims, Metric: "cosine",
		Normalized: true, Tokenizer: "voyage-upstream", MaxTokens: 32000}
	want.ID = p.ID
	if p != want {
		t.Fatalf("%+v", p)
	}
	if must(t, cfg("http://y")).Profile().ID != p.ID {
		t.Fatal("base URL must not affect the profile")
	}
	c := cfg("http://x")
	c.Dimensions = 4
	if must(t, c).Profile().ID == p.ID {
		t.Fatal("dimensions must change the ID")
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
		"model":     `{"model":"voyage-3","data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}]}`,
		"malformed": `{"data":`,
		"negtok":    `{"data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}],"usage":{"total_tokens":-1}}`,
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
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"total_tokens":1}}`)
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
	if err == nil || n.Load() != 4 || !strings.Contains(err.Error(), "HTTP 503") || strings.Contains(err.Error(), "SECRET") || *u.Calls != 4 || u.InputTokens != nil {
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
	if err == nil || strings.Contains(err.Error(), "127.0.0.1") || !strings.Contains(err.Error(), "attempts: 4") {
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
	e := must(t, cfg(s.URL))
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

func TestTokenSumOverflowIsUnknown(t *testing.T) {
	s, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}],"usage":{"total_tokens":9223372036854775807}}`)
	})
	c := cfg(s.URL)
	c.MaxBatchInputs = 1
	vecs, u, err := must(t, c).Embed(context.Background(), embed.KindQuery, []string{"a", "b"})
	if err != nil || len(vecs) != 2 || u.InputTokens != nil || *u.Calls != 2 {
		t.Fatalf("%v %+v", err, u)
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
