package storage

import (
	"context"
	"errors"

	"github.com/YegorMy/minerva/model"
)

// ErrProjectionNotEmpty is returned by ImportProjection when the target store already holds
// source rows. The check happens inside the writing transaction.
var ErrProjectionNotEmpty = errors.New("projection target store is not empty")

// RFC-014 G3 source projection DTOs. They live here (not in the projection package) so storage
// never imports the orchestration package. Every field is copied verbatim from the snapshot;
// nothing is re-encoded, re-numbered or re-timed by the writer.

// ProjectionOccurrence is one occurrence row of the copied revision.
type ProjectionOccurrence struct {
	ArtifactID string
	Locator    string
	Ordinal    int64
}

// ProjectionEvent is the current (visible) revision of one event with its ORIGINAL revision
// number, stored columns (body, raw, part_raw, digest) and all occurrences of that revision.
type ProjectionEvent struct {
	ID             string
	ConversationID string
	ArtifactID     string
	Revision       int64
	Digest         string
	Body           []byte
	Raw            []byte
	PartRaw        []byte
	Occurrences    []ProjectionOccurrence
}

// ProjectionArtifact is a hash-only placeholder under the ORIGINAL artifact ID: id, space,
// digest and size come from the snapshot metadata; no blob reference or body exists.
type ProjectionArtifact struct {
	ID, SpaceID, Digest string
	Size                int64
}

// Projection is the complete content of one source-only store.
type Projection struct {
	SpaceID       string
	Conversations []model.Conversation
	Artifacts     []ProjectionArtifact
	Events        []ProjectionEvent
	Binding       model.TimeBinding
}

// ProjectionWriter writes a Projection verbatim into an EMPTY store in one transaction.
// It refuses (ErrProjectionNotEmpty) before any write when the store holds source rows.
type ProjectionWriter interface {
	ImportProjection(ctx context.Context, auth model.Auth, p Projection) error
}
