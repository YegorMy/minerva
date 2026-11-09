package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func goodProj() ProjectionProfile {
	return ProjectionProfile{Name: "ru-en", Version: "1", Tokenizer: "tok@1", Normalizer: "nfkc@1",
		Stemmers: []string{"ru@1", "en@1"}, Chunker: "para@1",
		Params: ProjectionParams{MaxChunkBytes: 1000, OverlapBytes: 100, KeepIdentifiers: true}}
}

func goodEmb() EmbeddingProfile {
	return EmbeddingProfile{Provider: "fake", Model: "m", ModelRevision: "r1", Dimensions: 8, Metric: "cosine",
		Normalized: true, QueryPrep: "q: ", DocumentPrep: "d: ", Tokenizer: "t@1", MaxTokens: 512}
}

func TestProjectionProfileID(t *testing.T) {
	p := goodProj()
	id := ProjectionProfileID(p)
	if len(id) != 64 || id != ProjectionProfileID(p) {
		t.Fatal("not deterministic hex sha256")
	}
	p.ID = "anything"
	if ProjectionProfileID(p) != id {
		t.Fatal("ID field must be ignored")
	}
	mut := []func(*ProjectionProfile){
		func(p *ProjectionProfile) { p.Name = "x" },
		func(p *ProjectionProfile) { p.Version = "x" },
		func(p *ProjectionProfile) { p.Tokenizer = "x" },
		func(p *ProjectionProfile) { p.Normalizer = "x" },
		func(p *ProjectionProfile) { p.Stemmers = []string{"ru@1"} },
		func(p *ProjectionProfile) { p.Chunker = "x" },
		func(p *ProjectionProfile) { p.Params.MaxChunkBytes++ },
		func(p *ProjectionProfile) { p.Params.OverlapBytes++ },
		func(p *ProjectionProfile) { p.Params.KeepIdentifiers = false },
		func(p *ProjectionProfile) { p.Params.KeepNegation = true },
	}
	for i, m := range mut {
		q := goodProj()
		m(&q)
		if ProjectionProfileID(q) == id {
			t.Fatalf("mutation %d did not change ID", i)
		}
	}
	a, b := goodProj(), goodProj()
	a.Stemmers = nil
	b.Stemmers = []string{}
	if ProjectionProfileID(a) != ProjectionProfileID(b) {
		t.Fatal("nil and empty stemmers must hash equal")
	}
}

func TestEmbeddingProfileID(t *testing.T) {
	p := goodEmb()
	id := EmbeddingProfileID(p)
	p.ID = "x"
	if len(id) != 64 || EmbeddingProfileID(p) != id {
		t.Fatal("deterministic and ID-independent")
	}
	mut := []func(*EmbeddingProfile){
		func(p *EmbeddingProfile) { p.Provider = "x" },
		func(p *EmbeddingProfile) { p.Model = "x" },
		func(p *EmbeddingProfile) { p.ModelRevision = "x" },
		func(p *EmbeddingProfile) { p.Dimensions++ },
		func(p *EmbeddingProfile) { p.Metric = "dot" },
		func(p *EmbeddingProfile) { p.Normalized = false },
		func(p *EmbeddingProfile) { p.QueryPrep = "x" },
		func(p *EmbeddingProfile) { p.DocumentPrep = "x" },
		func(p *EmbeddingProfile) { p.Tokenizer = "x" },
		func(p *EmbeddingProfile) { p.MaxTokens++ },
	}
	for i, m := range mut {
		q := goodEmb()
		m(&q)
		if EmbeddingProfileID(q) == id {
			t.Fatalf("mutation %d did not change ID", i)
		}
	}
}

func TestProjectionValidate(t *testing.T) {
	p := goodProj()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	p.ID = ProjectionProfileID(p)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []func(*ProjectionProfile){
		func(p *ProjectionProfile) { p.ID = strings.Repeat("0", 64) },
		func(p *ProjectionProfile) { p.Name = "" },
		func(p *ProjectionProfile) { p.Version = "" },
		func(p *ProjectionProfile) { p.Tokenizer = "" },
		func(p *ProjectionProfile) { p.Normalizer = "" },
		func(p *ProjectionProfile) { p.Chunker = "" },
		func(p *ProjectionProfile) { p.Params.MaxChunkBytes = 0 },
		func(p *ProjectionProfile) { p.Params.OverlapBytes = -1 },
		func(p *ProjectionProfile) { p.Params.OverlapBytes = p.Params.MaxChunkBytes },
	}
	for i, m := range bad {
		q := goodProj()
		m(&q)
		if err := q.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("case %d: want ErrInvalid, got %v", i, err)
		}
	}
}

func TestEmbeddingValidate(t *testing.T) {
	p := goodEmb()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	p.ID = EmbeddingProfileID(p)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []func(*EmbeddingProfile){
		func(p *EmbeddingProfile) { p.ID = "wrong" },
		func(p *EmbeddingProfile) { p.Provider = "" },
		func(p *EmbeddingProfile) { p.Model = "" },
		func(p *EmbeddingProfile) { p.ModelRevision = "" },
		func(p *EmbeddingProfile) { p.Tokenizer = "" },
		func(p *EmbeddingProfile) { p.Dimensions = 0 },
		func(p *EmbeddingProfile) { p.MaxTokens = 0 },
		func(p *EmbeddingProfile) { p.Metric = "manhattan" },
		func(p *EmbeddingProfile) { p.Metric = "" },
	}
	for i, m := range bad {
		q := goodEmb()
		m(&q)
		if err := q.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("case %d: want ErrInvalid, got %v", i, err)
		}
	}
}

func TestUsageJSONNilOmitted(t *testing.T) {
	b, _ := json.Marshal(Usage{})
	if string(b) != "{}" {
		t.Fatalf("nil usage fields must be omitted, got %s", b)
	}
	n := int64(0)
	b, _ = json.Marshal(Usage{InputTokens: &n})
	var u Usage
	if err := json.Unmarshal(b, &u); err != nil || u.Calls != nil || u.InputTokens == nil || *u.InputTokens != 0 {
		t.Fatalf("known zero must survive, nil stay nil: %s %+v %v", b, u, err)
	}
}

func TestIndexDocumentJSONRoundTrip(t *testing.T) {
	d := IndexDocument{ID: "d1", SourceSpans: []SpanRef{{EventID: "e", Revision: 2, PartIndex: 0, Start: 1, End: 5}},
		ProjectionProfileID: "p", LexicalText: "lex", LexicalSHA256: "a", SourceSHA256: "b"}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var got IndexDocument
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != d.ID || len(got.SourceSpans) != 1 || got.SourceSpans[0] != d.SourceSpans[0] ||
		got.LexicalText != "lex" || got.LexicalSHA256 != "a" || got.SourceSHA256 != "b" || got.ProjectionProfileID != "p" {
		t.Fatalf("round trip mismatch: %+v", got)
	}
}

func TestIndexDocumentID(t *testing.T) {
	base := IndexDocument{ProjectionProfileID: "p", SourceSpans: []SpanRef{{EventID: "e", Revision: 1, Start: 0, End: 3}}, LexicalSHA256: "l", SourceSHA256: "s"}
	id := IndexDocumentID(base)
	if len(id) != 64 || id != IndexDocumentID(base) {
		t.Fatal("not deterministic hex sha256")
	}
	ign := base
	ign.ID, ign.LexicalText = "other", "text"
	if IndexDocumentID(ign) != id {
		t.Fatal("ID or LexicalText participates")
	}
	for name, mut := range map[string]func(d *IndexDocument){
		"profile": func(d *IndexDocument) { d.ProjectionProfileID = "q" },
		"lex":     func(d *IndexDocument) { d.LexicalSHA256 = "x" },
		"src":     func(d *IndexDocument) { d.SourceSHA256 = "x" },
		"span":    func(d *IndexDocument) { d.SourceSpans = []SpanRef{{EventID: "e", Revision: 2, Start: 0, End: 3}} },
	} {
		d := base
		mut(&d)
		if IndexDocumentID(d) == id {
			t.Fatalf("%s does not change the ID", name)
		}
	}
	if IndexDocumentID(IndexDocument{}) != IndexDocumentID(IndexDocument{SourceSpans: []SpanRef{}}) {
		t.Fatal("nil and empty spans differ")
	}
}

func sourceDoc() IndexDocument {
	return IndexDocument{SourceSpans: []SpanRef{{EventID: "ev1", Revision: 2, PartIndex: 1, Start: 3, End: 9}},
		ProjectionProfileID: "proj1", LexicalText: "x", LexicalSHA256: "aa", SourceSHA256: "bb"}
}

func memoryDoc() IndexDocument {
	return IndexDocument{Memory: &MemoryRef{Kind: RefBelief, ID: "b1", Revision: 2},
		Roots:               []EvidenceRef{evSpan("ev1", 0, 0, 4)},
		ProjectionProfileID: "proj1", LexicalText: "x", LexicalSHA256: "aa", SourceSHA256: "bb"}
}

// The golden values were computed with IndexDocumentID BEFORE memory and roots were added to
// the hashed form; changing them means every stored source document would be rewritten.
func TestIndexDocumentIDGolden(t *testing.T) {
	if got, want := IndexDocumentID(sourceDoc()), "5ff7460098af8ad96f3ad68b398ebc4c5f49c85cee06f94609cf8feedf1d8604"; got != want {
		t.Fatalf("source-only document ID changed: %s", got)
	}
	if got, want := IndexDocumentID(IndexDocument{ProjectionProfileID: "p"}), "4d59c35b20219ae86b6adf4c2b9e9f5640a59cada9bf415f78dd775db7e70af2"; got != want {
		t.Fatalf("empty-span document ID changed: %s", got)
	}
}

func TestIndexDocumentIDMemory(t *testing.T) {
	m := memoryDoc()
	id := IndexDocumentID(m)
	if id == IndexDocumentID(sourceDoc()) {
		t.Fatal("memory document must differ from a source document")
	}
	m2 := memoryDoc()
	m2.Memory.Revision = 3
	if IndexDocumentID(m2) == id {
		t.Fatal("memory revision must change the ID")
	}
	m3 := memoryDoc()
	m3.Roots = nil
	if IndexDocumentID(m3) == id {
		t.Fatal("roots must change the ID")
	}
	m4 := memoryDoc()
	m4.ID, m4.LexicalText = "other", "other"
	if IndexDocumentID(m4) != id {
		t.Fatal("document ID and lexical text must not participate")
	}
}

func TestIndexDocumentValidate(t *testing.T) {
	mut := func(f func(*IndexDocument)) IndexDocument { d := memoryDoc(); f(&d); return d }
	both := sourceDoc()
	both.Memory = memoryDoc().Memory
	rootsOnSource := sourceDoc()
	rootsOnSource.Roots = []EvidenceRef{evEvent("e")}
	tests := []struct {
		name string
		d    IndexDocument
		ok   bool
	}{
		{"source only", sourceDoc(), true},
		{"memory with roots", memoryDoc(), true},
		{"memory without roots", mut(func(d *IndexDocument) { d.Roots = nil }), true},
		{"neither target", IndexDocument{ProjectionProfileID: "p"}, false},
		{"both targets", both, false},
		{"roots with source target", rootsOnSource, false},
		{"memory is a correction", mut(func(d *IndexDocument) { d.Memory = &MemoryRef{Kind: RefCorrection, ID: "c", Revision: 1} }), false},
		{"memory ref malformed", mut(func(d *IndexDocument) { d.Memory = &MemoryRef{Kind: RefBelief, ID: "b"} }), false},
		{"root malformed", mut(func(d *IndexDocument) { d.Roots = []EvidenceRef{{}} }), false},
	}
	for _, tc := range tests {
		err := tc.d.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestBeliefGenerationKinds(t *testing.T) {
	if GenerationBeliefLexical != "belief_lexical" || GenerationBeliefVector != "belief_vector" {
		t.Fatal("belief generation kind values")
	}
	b, err := json.Marshal(GenerationManifest{MemoryWatermark: 7})
	if err != nil || !strings.Contains(string(b), `"memory_watermark":7`) {
		t.Fatalf("manifest json: %s %v", b, err)
	}
}

func TestDocHitAndRouteStatusJSON(t *testing.T) {
	// Source hits and routes marshal exactly as before the memory fields existed.
	b, err := json.Marshal(DocHit{DocID: "d", Rank: 1, Spans: []SpanRef{}})
	if err != nil || string(b) != `{"doc_id":"d","rank":1,"spans":[]}` {
		t.Fatalf("source hit: %s %v", b, err)
	}
	b, err = json.Marshal(RouteStatus{Name: "lexical", Status: "ok", CorpusWatermark: 3, ControlWatermark: 4})
	if err != nil || string(b) != `{"name":"lexical","status":"ok","corpus_watermark":3,"control_watermark":4}` {
		t.Fatalf("source route: %s %v", b, err)
	}
	b, err = json.Marshal(DocHit{DocID: "d", Rank: 1, Memory: &MemoryRef{Kind: RefBelief, ID: "b", Revision: 2}})
	if err != nil || !strings.Contains(string(b), `"memory":{"kind":"belief","id":"b","revision":2}`) {
		t.Fatalf("belief hit: %s %v", b, err)
	}
	b, err = json.Marshal(RouteStatus{Name: "belief_lexical", Status: "ok", MemoryWatermark: 9})
	if err != nil || !strings.Contains(string(b), `"memory_watermark":9`) {
		t.Fatalf("belief route: %s %v", b, err)
	}
}
