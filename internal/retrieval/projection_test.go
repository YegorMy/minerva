package retrieval

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
)

func TestProjectionMorphologyIdentifiersAndNegation(t *testing.T) {
	p, err := NewProjector(DefaultProjection())
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"машина", "машины"}, {"memories", "memory"}, {"МАШИНА", "машины"}, {"cafe\u0301", "café"}, {"API_07", "api_07"}} {
		a, _ := p.Normalize(pair[0])
		b, _ := p.Normalize(pair[1])
		if a != b || a == "" {
			t.Fatalf("%q != %q", a, b)
		}
	}
	// Snowball is suffix stemming, not lemmatization: this known inflection pair
	// does not conflate. Do not add a fixture-specific exception to hide the miss.
	memory, _ := p.Normalize("память")
	inflected, _ := p.Normalize("памяти")
	if memory == inflected {
		t.Fatal("revisit the pinned Snowball limitation")
	}
	a, _ := p.Normalize("не not API_07 projectID переносить memories")
	if !strings.HasPrefix(a, "не not ident") || !strings.Contains(a, "ident70726f6a6563746964") {
		t.Fatalf("lost negation or ID: %q", a)
	}
	b, _ := p.Normalize("API_08")
	id, _ := p.Normalize("API_07")
	if id == b {
		t.Fatal("identifiers merged")
	}
	if _, err := p.Normalize(string([]byte{0xff})); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestChunkCoverageExactBytesAndProfiles(t *testing.T) {
	profile := DefaultProjection()
	profile.Params.MaxChunkBytes = 11
	profile.Params.OverlapBytes = 4
	profile.ID = model.ProjectionProfileID(profile)
	p, err := NewProjector(profile)
	if err != nil {
		t.Fatal(err)
	}
	text := "Эхо память 🦉 e\u0301\r\nконец"
	source := model.SourcePart{Ref: model.EventRef{EventID: "e", Revision: 7, Parts: 2}, Parts: []model.Part{{Kind: "unknown", Text: "never index this"}, {Kind: "text", Text: text}}}
	chunks, err := p.Chunks(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 2 {
		t.Fatal("not chunked")
	}
	covered := make([]bool, len(text))
	ids := map[string]bool{}
	for _, c := range chunks {
		ref := c.Document.SourceSpans[0]
		if ref.Revision != 7 || ref.PartIndex != 1 || ref.Start >= ref.End || !utf8.ValidString(c.Source) || c.Source != text[ref.Start:ref.End] || len(c.Source) > 11 {
			t.Fatalf("invalid exact span: %+v", ref)
		}
		if ids[c.Document.ID] {
			t.Fatal("duplicate document ID")
		}
		ids[c.Document.ID] = true
		for i := ref.Start; i < ref.End; i++ {
			covered[i] = true
		}
		if c.Document.SourceSHA256 != hashText(c.Source) || c.Document.LexicalSHA256 != hashText(c.Document.LexicalText) {
			t.Fatal("wrong hash")
		}
	}
	for i, yes := range covered {
		if !yes {
			t.Fatalf("lost byte %d", i)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Chunks(ctx, source); err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
	profile.Version = "future"
	profile.ID = model.ProjectionProfileID(profile)
	if _, err := NewProjector(profile); err == nil {
		t.Fatal("unknown algorithm silently accepted")
	}
}

func TestChunksKeepsEventAboveTenThousandChunks(t *testing.T) {
	profile := DefaultProjection()
	profile.Params.MaxChunkBytes = 8
	profile.Params.OverlapBytes = 0
	profile.ID = model.ProjectionProfileID(profile)
	p, err := NewProjector(profile)
	if err != nil {
		t.Fatal(err)
	}
	source := model.SourcePart{Ref: model.EventRef{EventID: "e", Revision: 1, Parts: 1}, Parts: []model.Part{{Kind: "text", Text: strings.Repeat("abcdefg ", 10001)}}}
	chunks, err := p.Chunks(context.Background(), source)
	if err != nil || len(chunks) != 10001 {
		t.Fatalf("chunks %d: %v", len(chunks), err)
	}
}
