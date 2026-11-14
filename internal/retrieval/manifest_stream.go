package retrieval

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"

	"aluna/minerva/model"
)

// The v2 digest is SHA-256 of: schema + newline, each ChunkDescriptor as JSON +
// newline in (event, revision, part, start, end) order, then the summary JSON +
// newline with SHA256 omitted. The running state retains one projection ID,
// the previous span and the count.
type manifestStream struct {
	hash       hash.Hash
	last       model.SpanRef
	count      int64
	projection string
}

func newManifestStream() *manifestStream {
	h := sha256.New()
	h.Write([]byte(model.ChunkManifestStreamSchema + "\n"))
	return &manifestStream{hash: h}
}

func (h *manifestStream) add(d model.IndexDocument) error {
	c := model.ChunkDescriptor{DocumentID: d.ID, SourceSpans: d.SourceSpans, SourceSHA256: d.SourceSHA256, LexicalSHA256: d.LexicalSHA256}
	projection := h.projection
	if h.count == 0 {
		projection = d.ProjectionProfileID
	}
	if err := c.Validate(projection); err != nil {
		return err
	}
	sp := c.SourceSpans[0]
	if h.count > 0 && cmp.Or(cmp.Compare(h.last.EventID, sp.EventID), cmp.Compare(h.last.Revision, sp.Revision), cmp.Compare(h.last.PartIndex, sp.PartIndex), cmp.Compare(h.last.Start, sp.Start), cmp.Compare(h.last.End, sp.End)) >= 0 {
		return fmt.Errorf("chunk stream not in source order: %w", model.ErrInvalid)
	}
	if err := json.NewEncoder(h.hash).Encode(c); err != nil {
		return err
	}
	h.last, h.count = sp, h.count+1
	h.projection = projection
	return nil
}

func (h *manifestStream) finish(summary model.ChunkManifestSummary) (model.ChunkManifestSummary, error) {
	if h.count > 0 && h.projection != summary.Projection.ID {
		return model.ChunkManifestSummary{}, fmt.Errorf("chunk stream projection mismatch: %w", model.ErrInvalid)
	}
	summary.Schema, summary.Chunks, summary.SHA256 = model.ChunkManifestStreamSchema, h.count, ""
	if summary.Projection.Stemmers == nil {
		summary.Projection.Stemmers = []string{}
	}
	if err := json.NewEncoder(h.hash).Encode(summary); err != nil {
		return model.ChunkManifestSummary{}, err
	}
	summary.SHA256 = hex.EncodeToString(h.hash.Sum(nil))
	return summary, summary.Validate()
}
