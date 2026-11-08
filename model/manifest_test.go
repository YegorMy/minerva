package model

import (
	"errors"
	"strings"
	"testing"
)

func hx(c string) string { return strings.Repeat(c, 64) }

func testDescriptor(p ProjectionProfile, ev string, start, end int, src, lex string) ChunkDescriptor {
	spans := []SpanRef{{EventID: ev, Revision: 1, PartIndex: 0, Start: start, End: end}}
	return ChunkDescriptor{
		DocumentID: IndexDocumentID(IndexDocument{
			SourceSpans: spans, ProjectionProfileID: p.ID, LexicalSHA256: lex, SourceSHA256: src,
		}),
		SourceSpans: spans, SourceSHA256: src, LexicalSHA256: lex,
	}
}

func testManifest() ChunkManifest {
	p := ProjectionProfile{
		Name: "lexical", Version: "1", Tokenizer: "unicode", Normalizer: "nfkc",
		Stemmers: []string{"en"}, Chunker: "para",
		Params: ProjectionParams{MaxChunkBytes: 1024, OverlapBytes: 64, KeepIdentifiers: true},
	}
	p.ID = ProjectionProfileID(p)
	m := ChunkManifest{
		Schema: ChunkManifestSchema, SpaceID: "space-1", Projection: p,
		CorpusWatermark: 7, ControlWatermark: 3,
		Chunks: []ChunkDescriptor{
			testDescriptor(p, "e1", 0, 10, hx("a"), hx("b")),
			testDescriptor(p, "e2", 5, 20, hx("c"), hx("d")),
		},
	}
	m.SHA256 = ChunkManifestSHA256(m)
	return m
}

func TestChunkManifestHashGolden(t *testing.T) {
	const want = "bb13e927cc246d978785722a4b3409ade25bdba2ec84ac9617c9e3f0c5edfe0d"
	if got := ChunkManifestSHA256(testManifest()); got != want {
		t.Fatalf("golden hash changed: got %s", got)
	}
}

func TestChunkManifestHashProperties(t *testing.T) {
	base := testManifest()
	h := ChunkManifestSHA256(base)

	m := testManifest()
	m.SHA256 = "ignored"
	if ChunkManifestSHA256(m) != h {
		t.Fatal("SHA256 field must be ignored")
	}

	m = testManifest()
	m.Chunks[0], m.Chunks[1] = m.Chunks[1], m.Chunks[0]
	first := m.Chunks[0].DocumentID
	if ChunkManifestSHA256(m) != h {
		t.Fatal("input order must not change the hash")
	}
	if m.Chunks[0].DocumentID != first {
		t.Fatal("input mutated")
	}

	empty := ChunkManifest{Schema: ChunkManifestSchema, SpaceID: "s"}
	empty2 := empty
	empty2.Chunks = []ChunkDescriptor{}
	empty2.Projection.Stemmers = []string{}
	if ChunkManifestSHA256(empty) != ChunkManifestSHA256(empty2) {
		t.Fatal("nil vs empty Chunks/Stemmers must hash equal")
	}

	a, b := testManifest(), testManifest()
	a.Chunks[0].SourceSpans = nil
	b.Chunks[0].SourceSpans = []SpanRef{}
	if ChunkManifestSHA256(a) != ChunkManifestSHA256(b) {
		t.Fatal("nil vs empty SourceSpans must hash equal")
	}

	mutations := map[string]func(*ChunkManifest){
		"space":      func(m *ChunkManifest) { m.SpaceID = "other" },
		"corpus":     func(m *ChunkManifest) { m.CorpusWatermark++ },
		"control":    func(m *ChunkManifest) { m.ControlWatermark++ },
		"projection": func(m *ChunkManifest) { m.Projection.Params.OverlapBytes++ },
		"span":       func(m *ChunkManifest) { m.Chunks[1].SourceSpans[0].End++ },
		"docid":      func(m *ChunkManifest) { m.Chunks[0].DocumentID = "a0" },
		"source":     func(m *ChunkManifest) { m.Chunks[0].SourceSHA256 = "x" },
		"lexical":    func(m *ChunkManifest) { m.Chunks[1].LexicalSHA256 = "x" },
		"drop":       func(m *ChunkManifest) { m.Chunks = m.Chunks[:1] },
	}
	for name, mut := range mutations {
		m := testManifest()
		mut(&m)
		if ChunkManifestSHA256(m) == h {
			t.Errorf("%s: hash unchanged", name)
		}
	}
}

func TestValidSHA256Hex(t *testing.T) {
	for s, want := range map[string]bool{hx("a"): true, hx("0"): true, hx("A"): false, hx("g"): false, "": false, hx("a")[1:]: false, hx("a") + "a": false} {
		if ValidSHA256Hex(s) != want {
			t.Errorf("%q: want %v", s, want)
		}
	}
}

func TestChunkManifestValidate(t *testing.T) {
	if err := testManifest().Validate(); err != nil {
		t.Fatalf("valid manifest: %v", err)
	}
	u := testManifest()
	u.SHA256 = ""
	u.Chunks[0], u.Chunks[1] = u.Chunks[1], u.Chunks[0]
	if err := u.Validate(); err != nil {
		t.Fatalf("unsorted, unsealed manifest: %v", err)
	}
	e := testManifest()
	e.Chunks = nil
	e.SHA256 = ChunkManifestSHA256(e)
	if err := e.Validate(); err != nil {
		t.Fatalf("empty manifest: %v", err)
	}

	cases := map[string]func(*ChunkManifest){
		"schema":         func(m *ChunkManifest) { m.Schema = "x" },
		"space":          func(m *ChunkManifest) { m.SpaceID = "" },
		"projection id":  func(m *ChunkManifest) { m.Projection.ID = "" },
		"projection bad": func(m *ChunkManifest) { m.Projection.Name = "changed" },
		"projection inv": func(m *ChunkManifest) { m.Projection.Chunker = "" },
		"corpus neg":     func(m *ChunkManifest) { m.CorpusWatermark = -1 },
		"control neg":    func(m *ChunkManifest) { m.ControlWatermark = -1 },
		"nil spans":      func(m *ChunkManifest) { m.Chunks[0].SourceSpans = nil },
		"two spans": func(m *ChunkManifest) {
			s := m.Chunks[0].SourceSpans[0]
			m.Chunks[0].SourceSpans = []SpanRef{s, s}
		},
		"bad span":    func(m *ChunkManifest) { m.Chunks[0].SourceSpans[0].End = 0 },
		"source hash": func(m *ChunkManifest) { m.Chunks[0].SourceSHA256 = hx("A") },
		"lex hash":    func(m *ChunkManifest) { m.Chunks[1].LexicalSHA256 = "short" },
		"doc id":      func(m *ChunkManifest) { m.Chunks[0].DocumentID = hx("f") },
		"duplicate":   func(m *ChunkManifest) { m.Chunks[1] = m.Chunks[0] },
		"sha":         func(m *ChunkManifest) { m.SHA256 = "bad" },
	}
	for name, mut := range cases {
		m := testManifest()
		mut(&m)
		err := m.Validate()
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}
