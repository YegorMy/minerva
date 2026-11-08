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
