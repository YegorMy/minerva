package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func goodReranker() RerankerProfile {
	return RerankerProfile{
		Provider: "p", Model: "m", ModelRevision: "r1", Tokenizer: "t", TokenizerRevision: "t1",
		MaxPairTokens: 512, PairBound: "bound/1", Framing: "f/1", Instruction: "i",
		ScoreConvention: ScoreLogit, TruncationPolicy: TruncationReject, AdapterVersion: "a/1",
	}
}

func TestRerankerProfileID(t *testing.T) {
	p := goodReranker()
	id := RerankerProfileID(p)
	if len(id) != 64 || id != RerankerProfileID(p) {
		t.Fatalf("unstable id %q", id)
	}
	p.ID = "ignored"
	if RerankerProfileID(p) != id {
		t.Fatal("ID must be ignored in hash")
	}
	mut := map[string]func(*RerankerProfile){
		"provider":           func(p *RerankerProfile) { p.Provider = "x" },
		"model":              func(p *RerankerProfile) { p.Model = "x" },
		"model_revision":     func(p *RerankerProfile) { p.ModelRevision = "x" },
		"tokenizer":          func(p *RerankerProfile) { p.Tokenizer = "x" },
		"tokenizer_revision": func(p *RerankerProfile) { p.TokenizerRevision = "x" },
		"max_pair_tokens":    func(p *RerankerProfile) { p.MaxPairTokens++ },
		"pair_bound":         func(p *RerankerProfile) { p.PairBound = "x" },
		"framing":            func(p *RerankerProfile) { p.Framing = "x" },
		"instruction":        func(p *RerankerProfile) { p.Instruction = "x" },
		"score_convention":   func(p *RerankerProfile) { p.ScoreConvention = ScoreProbability },
		"truncation_policy":  func(p *RerankerProfile) { p.TruncationPolicy = "x" },
		"adapter_version":    func(p *RerankerProfile) { p.AdapterVersion = "x" },
	}
	for name, f := range mut {
		q := goodReranker()
		f(&q)
		if RerankerProfileID(q) == id {
			t.Errorf("%s does not change the id", name)
		}
	}
}

func TestRerankerProfileValidate(t *testing.T) {
	ok := goodReranker()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	ok.ID = RerankerProfileID(ok)
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	empty := goodReranker()
	empty.Framing, empty.Instruction = "", ""
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty framing/instruction must be allowed: %v", err)
	}
	bad := map[string]func(*RerankerProfile){
		"provider":      func(p *RerankerProfile) { p.Provider = "" },
		"model":         func(p *RerankerProfile) { p.Model = "" },
		"revision":      func(p *RerankerProfile) { p.ModelRevision = "" },
		"tokenizer":     func(p *RerankerProfile) { p.Tokenizer = "" },
		"tok revision":  func(p *RerankerProfile) { p.TokenizerRevision = "" },
		"pair bound":    func(p *RerankerProfile) { p.PairBound = "" },
		"adapter":       func(p *RerankerProfile) { p.AdapterVersion = "" },
		"zero tokens":   func(p *RerankerProfile) { p.MaxPairTokens = 0 },
		"neg tokens":    func(p *RerankerProfile) { p.MaxPairTokens = -1 },
		"convention":    func(p *RerankerProfile) { p.ScoreConvention = "raw" },
		"no convention": func(p *RerankerProfile) { p.ScoreConvention = "" },
		"truncate":      func(p *RerankerProfile) { p.TruncationPolicy = "truncate" },
		"no policy":     func(p *RerankerProfile) { p.TruncationPolicy = "" },
		"id mismatch":   func(p *RerankerProfile) { p.ID = strings.Repeat("0", 64) },
	}
	for name, f := range bad {
		p := goodReranker()
		f(&p)
		if err := p.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func goodSearch() SearchProfile {
	return SearchProfile{
		EmbeddingProfileID: strings.Repeat("a", 64), RerankerProfileID: strings.Repeat("b", 64),
		CandidatePolicy: "rerank-v1", DenseTopK: 50, LexicalTopK: 50, MaxPairs: 100,
	}
}

func TestSearchProfile(t *testing.T) {
	p := goodSearch()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	id := SearchProfileID(p)
	p.ID = id
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	p.ID = ""
	for name, f := range map[string]func(*SearchProfile){
		"emb": func(p *SearchProfile) { p.EmbeddingProfileID = strings.Repeat("c", 64) },
		"rr":  func(p *SearchProfile) { p.RerankerProfileID = strings.Repeat("c", 64) },
		"pol": func(p *SearchProfile) { p.CandidatePolicy = "x" },
		"d":   func(p *SearchProfile) { p.DenseTopK = 10 },
		"l":   func(p *SearchProfile) { p.LexicalTopK = 10 },
		"mp":  func(p *SearchProfile) { p.MaxPairs = 101 },
	} {
		q := goodSearch()
		f(&q)
		if SearchProfileID(q) == id {
			t.Errorf("%s does not change id", name)
		}
	}
	noRerank := SearchProfile{EmbeddingProfileID: strings.Repeat("a", 64), DenseTopK: 5}
	if err := noRerank.Validate(); err != nil {
		t.Fatalf("no reranker profile: %v", err)
	}
	bad := map[string]func(*SearchProfile){
		"no emb":             func(p *SearchProfile) { p.EmbeddingProfileID = "" },
		"emb not hex":        func(p *SearchProfile) { p.EmbeddingProfileID = strings.Repeat("z", 64) },
		"emb upper":          func(p *SearchProfile) { p.EmbeddingProfileID = strings.Repeat("A", 64) },
		"emb short":          func(p *SearchProfile) { p.EmbeddingProfileID = "ab" },
		"rr not hex":         func(p *SearchProfile) { p.RerankerProfileID = "nothex" },
		"no policy":          func(p *SearchProfile) { p.CandidatePolicy = "" },
		"neg dense":          func(p *SearchProfile) { p.DenseTopK = -1 },
		"neg lexical":        func(p *SearchProfile) { p.LexicalTopK = -1 },
		"neg pairs":          func(p *SearchProfile) { p.MaxPairs = -1 },
		"zero pairs":         func(p *SearchProfile) { p.MaxPairs = 0 },
		"pairs < dense":      func(p *SearchProfile) { p.DenseTopK = 101 },
		"pairs < lexical":    func(p *SearchProfile) { p.LexicalTopK = 101 },
		"pairs > 1000":       func(p *SearchProfile) { p.MaxPairs = 1001 },
		"id mismatch":        func(p *SearchProfile) { p.ID = strings.Repeat("0", 64) },
		"policy no reranker": func(p *SearchProfile) { p.RerankerProfileID = "" },
	}
	for name, f := range bad {
		q := goodSearch()
		f(&q)
		if err := q.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	edge := goodSearch()
	edge.DenseTopK, edge.LexicalTopK, edge.MaxPairs = 1000, 1000, 1000
	if err := edge.Validate(); err != nil {
		t.Fatalf("1000 allowed: %v", err)
	}
}

func TestRerankCoverageValidate(t *testing.T) {
	ok := RerankCoverage{Status: RerankOK, PoolCap: 100, CandidatesPooled: 80, CandidatesSent: 70}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{RerankUnavailable, RerankFailed, RerankNotSelected} {
		c := RerankCoverage{Status: s}
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	bad := map[string]RerankCoverage{
		"status":      {Status: "weird"},
		"no status":   {},
		"neg cap":     {Status: RerankOK, PoolCap: -1},
		"neg pooled":  {Status: RerankOK, CandidatesPooled: -1},
		"neg sent":    {Status: RerankOK, CandidatesSent: -1},
		"neg stale":   {Status: RerankOK, DroppedStale: -1},
		"neg denied":  {Status: RerankOK, DroppedDenied: -1},
		"neg deleted": {Status: RerankOK, DroppedDeleted: -1},
		"sent>pooled": {Status: RerankOK, PoolCap: 10, CandidatesPooled: 5, CandidatesSent: 6},
		"pooled>cap":  {Status: RerankOK, PoolCap: 5, CandidatesPooled: 6},
		"detail":      {Status: RerankFailed, Detail: strings.Repeat("x", MaxRerankDetailBytes+1)},
	}
	for name, c := range bad {
		if err := c.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func TestSearchCoverageJSONBackwardCompatible(t *testing.T) {
	c := SearchCoverage{Snapshot: "s", Strategy: StrategyDenseOnlyV1, Routes: []RouteStatus{}, Layers: []LayerCoverage{}}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"snapshot":"s","strategy":"dense-only-v1","routes":[],"layers":[],"truncated":false}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
	c.SearchProfileID = "sp"
	c.Rerank = &RerankCoverage{Status: RerankOK}
	b, _ = json.Marshal(c)
	var back SearchCoverage
	if err := json.Unmarshal(b, &back); err != nil || back.SearchProfileID != "sp" || back.Rerank == nil || back.Rerank.Status != RerankOK {
		t.Fatalf("round trip: %v %+v", err, back)
	}
}

func TestRerankStrategiesNotEnabled(t *testing.T) {
	for _, s := range []SearchStrategy{StrategyRerankV1, StrategyDenseRerankV1} {
		if _, err := EffectiveStrategy(s); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q must not be accepted yet: %v", s, err)
		}
		if s.Concrete() {
			t.Errorf("%q must not be Concrete yet", s)
		}
	}
	if StrategyRerankV1 != "rerank-v1" || StrategyDenseRerankV1 != "dense-rerank-v1" {
		t.Fatal("constant values changed")
	}
}
