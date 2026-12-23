package storage

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// EvidenceReuse provides a consistent active-generation receipt and bounded
// lookup by exact prepared input. Stores without it retain full rebuilds.
type EvidenceReuse interface {
	ActiveEvidenceBase(context.Context, model.Auth, string, model.GenerationKind) (model.GenerationManifest, bool, error)
	EvidenceVectorsByInput(context.Context, model.Auth, model.GenerationManifest, []string) (map[string][]float32, error)
}

// EvidenceChanges is the SQLite evidence builder's journal and inactive-copy path.
// An empty generation from BeginEvidenceDelta requests a full build to warm a copy.
type EvidenceChanges interface {
	BeginEvidenceDelta(context.Context, model.Auth, model.BuildRequest, string, string, string) (model.GenerationManifest, int64, error)
	ScanChangedSources(context.Context, model.Auth, string, int64, model.SourceCursor, model.ScanLimits) (model.SourceBatch, error)
	WalkChangedEvidenceDescriptors(context.Context, model.Auth, string, string, int64, func(model.IndexDocument) error) (retained []model.ManifestBucket, dirty []int, err error)
	WalkEvidenceDescriptors(context.Context, model.Auth, string, string, func(model.IndexDocument) error) (map[int]model.ManifestBucket, error)
}
