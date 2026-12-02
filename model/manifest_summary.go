package model

import (
	"errors"
	"fmt"
)

var ErrManifestMismatch = errors.New("evidence manifest mismatch")

// ChunkManifestStreamSchema pins the bucketed SHA-256 encoding used by evidence plans.
const ChunkManifestStreamSchema = "minerva.chunk-manifest/v3"

// ChunkManifestSummary pins a source epoch and chunk stream without retaining the inventory.
// SHA256 is deliberately different from the DocumentID-sorted v1 ChunkManifest hash.
type ChunkManifestSummary struct {
	Schema           string            `json:"schema"`
	SpaceID          string            `json:"space_id"`
	Projection       ProjectionProfile `json:"projection"`
	CorpusWatermark  int64             `json:"corpus_watermark"`
	ControlWatermark int64             `json:"control_watermark"`
	Chunks           int64             `json:"chunks"`
	SHA256           string            `json:"sha256,omitempty"`
}

// Validate checks summary metadata; the digest itself is reproduced only by a source scan.
func (m ChunkManifestSummary) Validate() error {
	if m.Schema != ChunkManifestStreamSchema || m.Chunks < 0 || !ValidSHA256Hex(m.SHA256) {
		return fmt.Errorf("chunk manifest summary: invalid schema, count or hash: %w", ErrInvalid)
	}
	return (ChunkManifest{Schema: ChunkManifestSchema, SpaceID: m.SpaceID, Projection: m.Projection, CorpusWatermark: m.CorpusWatermark, ControlWatermark: m.ControlWatermark}).Validate()
}
