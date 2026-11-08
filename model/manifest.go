package model

import (
	"fmt"
)

// ChunkManifestSchema identifies the canonical encoding of ChunkManifest.
const ChunkManifestSchema = "minerva.chunk-manifest/v1"

// ChunkManifest pins the exact set of index chunks a build produced or must produce for one
// space and projection at one corpus/control state. It never carries source text: chunks are
// identified by their content-addressed document ID, exact source spans and hashes.
// Canonical chunk order is ascending DocumentID (byte-wise string comparison).
type ChunkManifest struct {
	Schema           string               `json:"schema"`
	SpaceID          string               `json:"space_id"`
	Projection       ProjectionProfile    `json:"projection"`
	CorpusWatermark  int64                `json:"corpus_watermark"`
	ControlWatermark int64                `json:"control_watermark"`
	Chunks           []ChunkManifestEntry `json:"chunks"`
	SHA256           string               `json:"sha256"`
}

// ChunkManifestEntry identifies one index chunk by document ID, source spans and hashes.
type ChunkManifestEntry struct {
	DocumentID    string    `json:"document_id"`
	SourceSpans   []SpanRef `json:"source_spans"`
	SourceSHA256  string    `json:"source_sha256"`
	LexicalSHA256 string    `json:"lexical_sha256"`
}

// ChunkManifestSHA256 returns the hex SHA-256 content hash of m, ignoring m.SHA256. The
// canonical form is encoding/json of the typed struct in declared field order with SHA256 "",
// and a nil Chunks, nil entry SourceSpans and nil Projection.Stemmers each encoded as an
// empty list. The order of Chunks participates in the hash; it is never sorted here.
func ChunkManifestSHA256(m ChunkManifest) string {
	m.SHA256 = ""
	if m.Projection.Stemmers == nil {
		m.Projection.Stemmers = []string{}
	}
	chunks := make([]ChunkManifestEntry, len(m.Chunks))
	for i, c := range m.Chunks {
		if c.SourceSpans == nil {
			c.SourceSpans = []SpanRef{}
		}
		chunks[i] = c
	}
	m.Chunks = chunks
	return hashJSON(m)
}

// ValidateChunkManifest checks m against the v1 contract: schema, non-empty space, a
// content-addressed projection, non-negative watermarks, complete entries in strictly
// ascending DocumentID order (no duplicates), and a matching SHA256. An empty chunk list is
// valid. Errors wrap ErrInvalid and never include span contents.
func ValidateChunkManifest(m ChunkManifest) error {
	switch {
	case m.Schema != ChunkManifestSchema:
		return fmt.Errorf("chunk manifest: unknown schema: %w", ErrInvalid)
	case m.SpaceID == "":
		return fmt.Errorf("chunk manifest: empty space id: %w", ErrInvalid)
	case m.Projection.ID == "" || m.Projection.ID != ProjectionProfileID(m.Projection):
		return fmt.Errorf("chunk manifest: projection id mismatch: %w", ErrInvalid)
	case m.CorpusWatermark < 0 || m.ControlWatermark < 0:
		return fmt.Errorf("chunk manifest: negative watermark: %w", ErrInvalid)
	}
	for i, c := range m.Chunks {
		if c.DocumentID == "" {
			return fmt.Errorf("chunk %d: empty document id: %w", i, ErrInvalid)
		}
		if len(c.SourceSpans) == 0 {
			return fmt.Errorf("chunk %d: no source spans: %w", i, ErrInvalid)
		}
		if c.SourceSHA256 == "" || c.LexicalSHA256 == "" {
			return fmt.Errorf("chunk %d: empty hash: %w", i, ErrInvalid)
		}
		if i > 0 && m.Chunks[i-1].DocumentID >= c.DocumentID {
			return fmt.Errorf("chunk %d: not sorted: %w", i, ErrInvalid)
		}
	}
	if m.SHA256 != ChunkManifestSHA256(m) {
		return fmt.Errorf("chunk manifest: sha256 mismatch: %w", ErrInvalid)
	}
	return nil
}
