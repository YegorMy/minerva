package retrieval

import (
	"errors"
	"fmt"
	"testing"

	"aluna/minerva/model"
)

func TestManifestCollectorBoundsAndDuplicateLocations(t *testing.T) {
	p := DefaultProjection()
	d := model.IndexDocument{ProjectionProfileID: p.ID, SourceSpans: []model.SpanRef{{EventID: "e", Revision: 1, Start: 0, End: 1}}, SourceSHA256: hashText("a"), LexicalSHA256: hashText("a")}
	d.ID = model.IndexDocumentID(d)
	c := newManifestCollector("s", p, 0, 0)
	c.bytes = maxManifestBytes
	if err := c.add(d); !errors.Is(err, errOversized) {
		t.Fatal("byte bound ignored", err)
	}
	c = newManifestCollector("s", p, 0, 0)
	c.manifest.Chunks = make([]model.ChunkDescriptor, maxManifestChunks)
	if err := c.add(d); !errors.Is(err, errOversized) {
		t.Fatal("item bound ignored", err)
	}
	c = newManifestCollector("s", p, 0, 0)
	if err := c.add(d); err != nil {
		t.Fatal(err)
	}
	if err := c.add(d); err != nil {
		t.Fatal(err)
	}
	if _, err := c.finish(); err == nil {
		t.Fatal("duplicate source location accepted")
	}
}

func streamDoc(i int, p model.ProjectionProfile) model.IndexDocument {
	d := model.IndexDocument{ProjectionProfileID: p.ID, SourceSpans: []model.SpanRef{{EventID: fmt.Sprintf("e%06d", i), Revision: 1, End: 1}}, SourceSHA256: hashText("a"), LexicalSHA256: hashText("a")}
	d.ID = model.IndexDocumentID(d)
	return d
}

func TestManifestStreamEncodingAndSourceOrder(t *testing.T) {
	p := model.ProjectionProfile{Name: "lexical", Version: "1", Tokenizer: "unicode", Normalizer: "nfkc", Stemmers: []string{"en"}, Chunker: "para", Params: model.ProjectionParams{MaxChunkBytes: 1024, OverlapBytes: 64, KeepIdentifiers: true}}
	p.ID = model.ProjectionProfileID(p)
	h := newManifestStream()
	for i := 0; i < 3; i++ {
		if err := h.add(streamDoc(i, p)); err != nil {
			t.Fatal(err)
		}
	}
	// Computed independently from the documented JSONL encoding; do not rewrite on format changes.
	const want = "1aef66a585d1e34b12a9a65a96afe0124e7abcf4434a5f88042ea4db638d9695"
	if err := h.add(streamDoc(2, p)); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("duplicate accepted", err)
	}
	if err := h.add(streamDoc(0, p)); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("reordered stream accepted", err)
	}
	got, err := h.finish(model.ChunkManifestSummary{SpaceID: "s", Projection: p, CorpusWatermark: 7, ControlWatermark: 2})
	if err != nil || got.SHA256 != want {
		t.Fatalf("canonical v2 stream changed: %+v %v", got, err)
	}

}

func TestManifestStreamExceedsLegacyInventoryLimit(t *testing.T) {
	p := DefaultProjection()
	h := newManifestStream()
	for i := 0; i <= maxManifestChunks; i++ {
		if err := h.add(streamDoc(i, p)); err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
	}
	got, err := h.finish(model.ChunkManifestSummary{SpaceID: "s", Projection: p})
	if err != nil || got.Chunks != maxManifestChunks+1 || got.Validate() != nil {
		t.Fatalf("large stream: %+v %v", got, err)
	}
}

func TestManifestStreamRejectsProjectionMismatch(t *testing.T) {
	p := DefaultProjection()
	h := newManifestStream()
	if err := h.add(streamDoc(0, p)); err != nil {
		t.Fatal(err)
	}
	p.Params.OverlapBytes++
	p.ID = model.ProjectionProfileID(p)
	if err := h.add(streamDoc(1, p)); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("mixed projections accepted", err)
	}
	if _, err := h.finish(model.ChunkManifestSummary{SpaceID: "s", Projection: p}); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("wrong header projection accepted", err)
	}
}
