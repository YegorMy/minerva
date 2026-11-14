package model

import (
	"fmt"
)

// ChunkManifestSchema identifies the canonical encoding of ChunkManifest.
const ChunkManifestSchema = "minerva.chunk-manifest/v1"

// ChunkManifest is the legacy v1 inventory for scope inspection and archived digests.
// New builds use ChunkManifestSummary.SHA256. It never carries source text: chunks are
// identified by their content-addressed document ID, exact source spans and hashes.
// Canonical chunk order is ascending DocumentID (byte-wise string comparison); the order of
// Chunks participates in the hash, and Validate requires it.
type ChunkManifest struct {
	Schema           string            `json:"schema"`
	SpaceID          string            `json:"space_id"`
	Projection       ProjectionProfile `json:"projection"`
	CorpusWatermark  int64             `json:"corpus_watermark"`
	ControlWatermark int64             `json:"control_watermark"`
	Chunks           []ChunkDescriptor `json:"chunks"`
	SHA256           string            `json:"sha256,omitempty"`
}

// ChunkDescriptor identifies one index chunk by document ID, exactly one source span and the
// source and lexical hashes. DocumentID is IndexDocumentID of the chunk under the manifest projection.
type ChunkDescriptor struct {
	DocumentID    string    `json:"document_id"`
	SourceSpans   []SpanRef `json:"source_spans"`
	SourceSHA256  string    `json:"source_sha256"`
	LexicalSHA256 string    `json:"lexical_sha256"`
}

// ValidSHA256Hex reports whether s is a lowercase 64-character hex string.
func ValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ChunkManifestSHA256 returns the hex SHA-256 content hash of m, ignoring m.SHA256. The
// canonical form is encoding/json of the typed struct in declared field order with SHA256 "",
// Chunks in the order given (never sorted here; m is not mutated), and a nil Chunks,
// nil descriptor SourceSpans and nil Projection.Stemmers each encoded as an empty list.
func ChunkManifestSHA256(m ChunkManifest) string {
	m.SHA256 = ""
	if m.Projection.Stemmers == nil {
		m.Projection.Stemmers = []string{}
	}
	chunks := make([]ChunkDescriptor, len(m.Chunks))
	for i, c := range m.Chunks {
		if c.SourceSpans == nil {
			c.SourceSpans = []SpanRef{}
		}
		chunks[i] = c
	}
	m.Chunks = chunks
	return hashJSON(m)
}

// Validate checks m against the v1 contract: schema, non-empty space, a valid
// content-addressed projection, non-negative watermarks, Chunks strictly ascending by DocumentID (rejecting duplicates),
// descriptors with exactly one well-shaped span, lowercase 64-hex hashes and a DocumentID equal
// to IndexDocumentID of the chunk, and, when m.SHA256 is non-empty, a matching hash. An empty
// chunk list and an empty SHA256 are valid. Errors wrap ErrInvalid and never include span contents.
func (m ChunkManifest) Validate() error {
	if m.Schema != ChunkManifestSchema {
		return fmt.Errorf("chunk manifest: unknown schema: %w", ErrInvalid)
	}
	if m.SpaceID == "" {
		return fmt.Errorf("chunk manifest: empty space id: %w", ErrInvalid)
	}
	if err := m.Projection.Validate(); err != nil {
		return fmt.Errorf("chunk manifest: %w", err)
	}
	if m.Projection.ID != ProjectionProfileID(m.Projection) {
		return fmt.Errorf("chunk manifest: projection id mismatch: %w", ErrInvalid)
	}
	if m.CorpusWatermark < 0 || m.ControlWatermark < 0 {
		return fmt.Errorf("chunk manifest: negative watermark: %w", ErrInvalid)
	}
	for i, c := range m.Chunks {
		if err := c.Validate(m.Projection.ID); err != nil {
			return fmt.Errorf("chunk %d: %w", i, err)
		}
		if i > 0 && m.Chunks[i-1].DocumentID >= c.DocumentID {
			return fmt.Errorf("chunk %d: not sorted: %w", i, ErrInvalid)
		}
	}
	if m.SHA256 != "" && m.SHA256 != ChunkManifestSHA256(m) {
		return fmt.Errorf("chunk manifest: sha256 mismatch: %w", ErrInvalid)
	}
	return nil
}

// Validate checks a descriptor's span, hashes and document identity under projectionID.
func (c ChunkDescriptor) Validate(projectionID string) error {
	if len(c.SourceSpans) != 1 {
		return fmt.Errorf("need exactly one source span: %w", ErrInvalid)
	}
	if err := c.SourceSpans[0].ValidateShape(); err != nil {
		return fmt.Errorf("bad span: %w", err)
	}
	if !ValidSHA256Hex(c.SourceSHA256) || !ValidSHA256Hex(c.LexicalSHA256) {
		return fmt.Errorf("bad hash: %w", ErrInvalid)
	}
	want := IndexDocumentID(IndexDocument{
		SourceSpans:         c.SourceSpans,
		ProjectionProfileID: projectionID,
		LexicalSHA256:       c.LexicalSHA256,
		SourceSHA256:        c.SourceSHA256,
	})
	if c.DocumentID != want {
		return fmt.Errorf("document id mismatch: %w", ErrInvalid)
	}
	return nil
}
