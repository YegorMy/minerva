package retrieval

import (
	"errors"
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
