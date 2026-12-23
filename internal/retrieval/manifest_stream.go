package retrieval

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"maps"
	"slices"

	"github.com/YegorMy/minerva/model"
)

var emptyBucketZero = model.ManifestBucket{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}

// Each leaf hashes the descriptor JSON lines in source order. The root hashes
// the schema line, the ordered nonempty bucket JSON lines, then the summary line.
type manifestStream struct {
	hash       hash.Hash
	current    int
	last       model.SpanRef
	count      int64 // descriptors actually visited
	projection string
	buckets    map[int]model.ManifestBucket
}

func newManifestStream() *manifestStream {
	return &manifestStream{current: -1, hash: sha256.New(), buckets: make(map[int]model.ManifestBucket)}
}

func (h *manifestStream) closeBucket() {
	if h.current >= 0 {
		b := h.buckets[h.current]
		b.SHA256 = hex.EncodeToString(h.hash.Sum(nil))
		h.buckets[h.current] = b
		h.current = -1
	}
}

func (h *manifestStream) add(d model.IndexDocument) error {
	c := model.ChunkDescriptor{DocumentID: d.ID, SourceSpans: d.SourceSpans, SourceSHA256: d.SourceSHA256, LexicalSHA256: d.LexicalSHA256}
	if h.count == 0 {
		h.projection = d.ProjectionProfileID
	}
	if err := c.Validate(h.projection); err != nil {
		return err
	}
	sp := c.SourceSpans[0]
	if h.count > 0 && cmp.Or(cmp.Compare(h.last.EventID, sp.EventID), cmp.Compare(h.last.Revision, sp.Revision), cmp.Compare(h.last.PartIndex, sp.PartIndex), cmp.Compare(h.last.Start, sp.Start), cmp.Compare(h.last.End, sp.End)) >= 0 {
		return fmt.Errorf("chunk stream not in source order: %w", model.ErrInvalid)
	}
	i := model.ManifestBucketFor(sp.EventID)
	if h.current != i {
		h.closeBucket()
		h.hash.Reset()
		h.current = i
	}
	if err := json.NewEncoder(h.hash).Encode(c); err != nil {
		return err
	}
	b := h.buckets[i]
	b.Bucket, b.Docs = i, b.Docs+1
	h.buckets[i] = b
	h.last, h.count = sp, h.count+1
	return nil
}

// A zero count removes a bucket. Bucket zero is retained even when empty so
// that a sealed empty slot can be distinguished from a pre-v3 slot.
func (h *manifestStream) updates(dirty []int, retained []model.ManifestBucket) []model.ManifestBucket {
	h.closeBucket()
	var updates []model.ManifestBucket
	for _, b := range h.buckets {
		updates = append(updates, b)
	}
	for _, i := range dirty {
		if _, ok := h.buckets[i]; !ok && i != 0 {
			updates = append(updates, model.ManifestBucket{Bucket: i})
		}
	}
	for _, b := range retained {
		h.buckets[b.Bucket] = b
	}
	if _, ok := h.buckets[0]; !ok {
		h.buckets[0] = emptyBucketZero
		updates = append(updates, h.buckets[0])
	}
	return updates
}

func (h *manifestStream) finish(summary model.ChunkManifestSummary) (model.ChunkManifestSummary, error) {
	h.closeBucket()
	if h.count > 0 && h.projection != summary.Projection.ID {
		return model.ChunkManifestSummary{}, fmt.Errorf("chunk stream projection mismatch: %w", model.ErrInvalid)
	}
	root := sha256.New()
	fmt.Fprintln(root, model.ChunkManifestStreamSchema)
	enc := json.NewEncoder(root)
	summary.Schema, summary.Chunks, summary.SHA256 = model.ChunkManifestStreamSchema, 0, ""
	for _, i := range slices.Sorted(maps.Keys(h.buckets)) {
		b := h.buckets[i]
		if b.Docs == 0 {
			continue
		}
		summary.Chunks += b.Docs
		if err := enc.Encode(b); err != nil {
			return model.ChunkManifestSummary{}, err
		}
	}
	if summary.Projection.Stemmers == nil {
		summary.Projection.Stemmers = []string{}
	}
	if err := enc.Encode(summary); err != nil {
		return model.ChunkManifestSummary{}, err
	}
	summary.SHA256 = hex.EncodeToString(root.Sum(nil))
	return summary, summary.Validate()
}
