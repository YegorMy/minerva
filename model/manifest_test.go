package model

import (
	"errors"
	"testing"
)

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
		Chunks: []ChunkManifestEntry{
			{DocumentID: "a1", SourceSpans: []SpanRef{{EventID: "e1", Revision: 1, PartIndex: 0, Start: 0, End: 10}}, SourceSHA256: "s1", LexicalSHA256: "l1"},
			{DocumentID: "b2", SourceSpans: []SpanRef{{EventID: "e2", Revision: 2, PartIndex: 1, Start: 5, End: 20}}, SourceSHA256: "s2", LexicalSHA256: "l2"},
		},
	}
	m.SHA256 = ChunkManifestSHA256(m)
	return m
}

func TestChunkManifestHashGolden(t *testing.T) {
	const want = "3a5c7542c6b0c03ad48e3271698cd598a4a016081088a2e508432c9e0944b155"
	if got := ChunkManifestSHA256(testManifest()); got != want {
		t.Fatalf("golden hash changed: got %s", got)
	}
}

func TestChunkManifestHashProperties(t *testing.T) {
	base := testManifest()
	h := ChunkManifestSHA256(base)

	m := base
	m.SHA256 = "ignored"
	if ChunkManifestSHA256(m) != h {
		t.Fatal("SHA256 field must be ignored")
	}

	empty := ChunkManifest{Schema: ChunkManifestSchema, SpaceID: "s"}
	empty2 := empty
	empty2.Chunks = []ChunkManifestEntry{}
	empty2.Projection.Stemmers = []string{}
	if ChunkManifestSHA256(empty) != ChunkManifestSHA256(empty2) {
		t.Fatal("nil vs empty Chunks/Stemmers must hash equal")
	}

	a := testManifest()
	a.Chunks[0].SourceSpans = nil
	b := testManifest()
	b.Chunks[0].SourceSpans = []SpanRef{}
	if ChunkManifestSHA256(a) != ChunkManifestSHA256(b) {
		t.Fatal("nil vs empty SourceSpans must hash equal")
	}

	mutations := map[string]func(*ChunkManifest){
		"reorder":    func(m *ChunkManifest) { m.Chunks[0], m.Chunks[1] = m.Chunks[1], m.Chunks[0] },
		"space":      func(m *ChunkManifest) { m.SpaceID = "other" },
		"corpus":     func(m *ChunkManifest) { m.CorpusWatermark++ },
		"control":    func(m *ChunkManifest) { m.ControlWatermark++ },
		"projection": func(m *ChunkManifest) { m.Projection.Params.OverlapBytes++ },
		"span":       func(m *ChunkManifest) { m.Chunks[1].SourceSpans[0].End++ },
		"docid":      func(m *ChunkManifest) { m.Chunks[0].DocumentID = "a0" },
		"source":     func(m *ChunkManifest) { m.Chunks[0].SourceSHA256 = "x" },
		"lexical":    func(m *ChunkManifest) { m.Chunks[1].LexicalSHA256 = "x" },
	}
	for name, mut := range mutations {
		m := testManifest()
		mut(&m)
		if ChunkManifestSHA256(m) == h {
			t.Errorf("%s: hash unchanged", name)
		}
	}
}

func TestValidateChunkManifest(t *testing.T) {
	if err := ValidateChunkManifest(testManifest()); err != nil {
		t.Fatalf("valid manifest: %v", err)
	}
	e := testManifest()
	e.Chunks = nil
	e.SHA256 = ChunkManifestSHA256(e)
	if err := ValidateChunkManifest(e); err != nil {
		t.Fatalf("empty manifest: %v", err)
	}

	cases := map[string]func(*ChunkManifest){
		"schema":        func(m *ChunkManifest) { m.Schema = "x" },
		"space":         func(m *ChunkManifest) { m.SpaceID = "" },
		"projection id": func(m *ChunkManifest) { m.Projection.ID = "" },
		"projection bad": func(m *ChunkManifest) {
			m.Projection.Name = "changed"
		},
		"corpus neg":  func(m *ChunkManifest) { m.CorpusWatermark = -1 },
		"control neg": func(m *ChunkManifest) { m.ControlWatermark = -1 },
		"doc id":      func(m *ChunkManifest) { m.Chunks[0].DocumentID = "" },
		"nil spans":   func(m *ChunkManifest) { m.Chunks[0].SourceSpans = nil },
		"empty spans": func(m *ChunkManifest) { m.Chunks[0].SourceSpans = []SpanRef{} },
		"source hash": func(m *ChunkManifest) { m.Chunks[0].SourceSHA256 = "" },
		"lex hash":    func(m *ChunkManifest) { m.Chunks[1].LexicalSHA256 = "" },
		"unsorted":    func(m *ChunkManifest) { m.Chunks[0], m.Chunks[1] = m.Chunks[1], m.Chunks[0] },
		"duplicate":   func(m *ChunkManifest) { m.Chunks[1].DocumentID = m.Chunks[0].DocumentID },
		"sha":         func(m *ChunkManifest) { m.SHA256 = "bad" },
	}
	for name, mut := range cases {
		m := testManifest()
		mut(&m)
		// re-seal where the case targets a field other than the hash, so the intended check fires
		if name != "sha" && name != "projection bad" && name != "projection id" {
			m.SHA256 = ChunkManifestSHA256(m)
		}
		err := ValidateChunkManifest(m)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}
