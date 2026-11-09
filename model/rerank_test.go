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
	edge.DenseTopK, edge.LexicalTopK, edge.MaxPairs = 500, 500, 1000
	if err := edge.Validate(); err != nil {
		t.Fatalf("500+500 cap 1000 allowed: %v", err)
	}
	dense := goodSearch()
	dense.CandidatePolicy, dense.LexicalTopK, dense.MaxPairs = CandidatePolicyDenseRerankV1, 0, 50
	if err := dense.Validate(); err != nil {
		t.Fatalf("dense-rerank-v1 50/50: %v", err)
	}
	for name, f := range map[string]func(*SearchProfile){
		"union exceeds cap":    func(p *SearchProfile) { p.MaxPairs = 50 },
		"union 1 over":         func(p *SearchProfile) { p.MaxPairs = 99 },
		"1000+1000":            func(p *SearchProfile) { p.DenseTopK, p.LexicalTopK, p.MaxPairs = 1000, 1000, 1000 },
		"overflow":             func(p *SearchProfile) { p.DenseTopK, p.LexicalTopK = int(^uint(0)>>1), int(^uint(0)>>1) },
		"zero dense":           func(p *SearchProfile) { p.DenseTopK = 0 },
		"zero lexical":         func(p *SearchProfile) { p.LexicalTopK = 0 },
		"unknown policy":       func(p *SearchProfile) { p.CandidatePolicy = "rerank-v2" },
		"dense policy lexical": func(p *SearchProfile) { p.CandidatePolicy = CandidatePolicyDenseRerankV1; p.LexicalTopK = 1 },
		"dense policy zero k": func(p *SearchProfile) {
			p.CandidatePolicy, p.LexicalTopK, p.DenseTopK = CandidatePolicyDenseRerankV1, 0, 0
		},
		"dense policy over cap": func(p *SearchProfile) {
			p.CandidatePolicy, p.LexicalTopK, p.DenseTopK, p.MaxPairs = CandidatePolicyDenseRerankV1, 0, 51, 50
		},
		"invalid utf8 policy": func(p *SearchProfile) { p.CandidatePolicy = "rerank-v1\xff" },
	} {
		q := goodSearch()
		f(&q)
		if err := q.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func i64(v int64) *int64 { return &v }

func TestRerankCoverageValidate(t *testing.T) {
	good := map[string]RerankCoverage{
		"full pass":        {Status: RerankOK, PoolCap: 100, CandidatesPooled: 80, CandidatesSubmitted: 70, DroppedStale: 4, DroppedDenied: 3, DroppedDeleted: 3, PostFiltered: 2, Usage: RerankUsage{Calls: i64(1), TotalTokens: i64(900)}},
		"all filtered":     {Status: RerankOK, PoolCap: 100, CandidatesPooled: 5, DroppedStale: 5, Usage: RerankUsage{Calls: i64(0)}},
		"empty pool":       {Status: RerankOK, PoolCap: 100},
		"failed preflight": {Status: RerankFailed, PoolCap: 100, CandidatesPooled: 50, CandidatesSubmitted: 10, DroppedStale: 1},
		"failed after":     {Status: RerankFailed, PoolCap: 100, CandidatesPooled: 10, CandidatesSubmitted: 10, Detail: "provider error"},
		"unavailable":      {Status: RerankUnavailable},
		"deleted post rpc": {Status: RerankOK, PoolCap: 10, CandidatesPooled: 10, CandidatesSubmitted: 10, PostFiltered: 10},
		"not selected":     {Status: RerankNotSelected},
		"status drops":     {Status: RerankOK, PoolCap: 200, CandidatesPooled: 100, CandidatesSubmitted: 90, DroppedStale: 2, DroppedStatus: 8, PostFiltered: 1},
		"only status":      {Status: RerankFailed, PoolCap: 10, CandidatesPooled: 10, DroppedStatus: 10},
	}
	for name, c := range good {
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	max := int(^uint(0) >> 1)
	bad := map[string]RerankCoverage{
		"status":              {Status: "weird"},
		"no status":           {},
		"neg cap":             {Status: RerankOK, PoolCap: -1},
		"neg pooled":          {Status: RerankOK, CandidatesPooled: -1},
		"neg submitted":       {Status: RerankOK, CandidatesSubmitted: -1},
		"neg stale":           {Status: RerankOK, DroppedStale: -1},
		"neg denied":          {Status: RerankOK, DroppedDenied: -1},
		"neg deleted":         {Status: RerankOK, DroppedDeleted: -1},
		"neg post":            {Status: RerankOK, PostFiltered: -1},
		"neg status":          {Status: RerankOK, DroppedStatus: -1},
		"status unbalanced":   {Status: RerankOK, PoolCap: 10, CandidatesPooled: 10, CandidatesSubmitted: 5, DroppedStale: 2, DroppedStatus: 2},
		"status > remainder":  {Status: RerankFailed, PoolCap: 10, CandidatesPooled: 10, CandidatesSubmitted: 8, DroppedStale: 1, DroppedStatus: 2},
		"status overflow":     {Status: RerankOK, PoolCap: 10, CandidatesPooled: 10, DroppedStale: max, DroppedStatus: max},
		"not_selected status": {Status: RerankNotSelected, DroppedStatus: 1},
		"submitted>pooled":    {Status: RerankOK, PoolCap: 10, CandidatesPooled: 5, CandidatesSubmitted: 6},
		"pooled>cap":          {Status: RerankOK, PoolCap: 5, CandidatesPooled: 6},
		"reviewer example":    {Status: RerankOK, PoolCap: 1, CandidatesPooled: 1, CandidatesSubmitted: 1, DroppedStale: 100},
		"drops fail too":      {Status: RerankFailed, PoolCap: 1, CandidatesPooled: 1, CandidatesSubmitted: 1, DroppedStale: 100},
		"drops > remainder":   {Status: RerankFailed, PoolCap: 10, CandidatesPooled: 10, CandidatesSubmitted: 8, DroppedStale: 1, DroppedDenied: 1, DroppedDeleted: 1},
		"ok drops short":      {Status: RerankOK, PoolCap: 10, CandidatesPooled: 10, CandidatesSubmitted: 5, DroppedStale: 2},
		"post > submitted":    {Status: RerankOK, PoolCap: 10, CandidatesPooled: 10, CandidatesSubmitted: 3, DroppedStale: 7, PostFiltered: 4},
		"overflow drops":      {Status: RerankOK, PoolCap: 10, CandidatesPooled: 10, DroppedStale: max, DroppedDenied: max, DroppedDeleted: max},
		"detail long":         {Status: RerankFailed, Detail: strings.Repeat("x", MaxRerankDetailBytes+1)},
		"detail utf8":         {Status: RerankFailed, Detail: "bad\xff"},
		"neg usage":           {Status: RerankOK, Usage: RerankUsage{TotalTokens: i64(-1)}},
		"not_selected pooled": {Status: RerankNotSelected, CandidatesPooled: 1, PoolCap: 1},
		"not_selected post":   {Status: RerankNotSelected, PostFiltered: 1},
		"not_selected usage":  {Status: RerankNotSelected, Usage: RerankUsage{Calls: i64(0)}},
	}
	for name, c := range bad {
		if err := c.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func TestInvalidUTF8NotHashable(t *testing.T) {
	a, b := goodReranker(), goodReranker()
	a.Model, b.Model = "m\xff", "m\xfe"
	if RerankerProfileID(a) != RerankerProfileID(b) {
		t.Skip("json no longer collapses invalid bytes")
	}
	if a.Validate() == nil || b.Validate() == nil {
		t.Fatal("colliding invalid-UTF-8 profiles must be rejected")
	}
	for name, f := range map[string]func(*RerankerProfile){
		"provider": func(p *RerankerProfile) { p.Provider = "\xff" }, "model": func(p *RerankerProfile) { p.Model = "\xff" },
		"revision": func(p *RerankerProfile) { p.ModelRevision = "\xff" }, "tokenizer": func(p *RerankerProfile) { p.Tokenizer = "\xff" },
		"tokrev": func(p *RerankerProfile) { p.TokenizerRevision = "\xff" }, "bound": func(p *RerankerProfile) { p.PairBound = "\xff" },
		"framing": func(p *RerankerProfile) { p.Framing = "\xff" }, "instruction": func(p *RerankerProfile) { p.Instruction = "\xff" },
		"adapter": func(p *RerankerProfile) { p.AdapterVersion = "\xff" },
	} {
		p := goodReranker()
		f(&p)
		if err := p.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok := goodReranker()
	ok.Instruction = "real \uFFFD char"
	if err := ok.Validate(); err != nil {
		t.Fatalf("real U+FFFD allowed: %v", err)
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

func TestRerankCoverageJSONDroppedStatusOmitEmpty(t *testing.T) {
	c := RerankCoverage{ProfileID: "p", Status: RerankOK, PoolCap: 10, CandidatesPooled: 8, CandidatesSubmitted: 6, DroppedStale: 1, DroppedDenied: 1, PostFiltered: 2, Usage: RerankUsage{Calls: i64(1)}}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"profile_id":"p","status":"ok","pool_cap":10,"candidates_pooled":8,"candidates_submitted":6,"dropped_stale":1,"dropped_denied":1,"dropped_deleted":0,"post_filtered":2,"usage":{"calls":1}}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
	c.DroppedStale, c.DroppedStatus = 0, 1
	b, _ = json.Marshal(c)
	if !strings.Contains(string(b), `"dropped_status":1`) {
		t.Fatalf("dropped_status missing: %s", b)
	}
}

func TestRerankStrategiesEnabled(t *testing.T) {
	for _, s := range []SearchStrategy{StrategyRerankV1, StrategyDenseRerankV1} {
		if got, err := EffectiveStrategy(s); err != nil || got != s {
			t.Errorf("%q must be accepted: %v", s, err)
		}
		if !s.Concrete() {
			t.Errorf("%q must be Concrete", s)
		}
	}
	if StrategyRerankV1 != "rerank-v1" || StrategyDenseRerankV1 != "dense-rerank-v1" {
		t.Fatal("constant values changed")
	}
}
