// Package store binds a Minerva store to a frozen split and to its derived indexes. Build
// verifies the scope before indexing; Verify re-reads the live store and refuses drift. It
// never extracts and never writes beliefs or sources.
//
// Three identities stay distinct: the pre-build snapshot hash (supplied by the caller, who
// copied the store before opening it), the canonical logical source identity (shared by raw,
// Terra and Luna stores of one split, independent of file bytes and profiles) and the
// post-build generation manifests.
package store

import (
	"context"
	"errors"

	"aluna/minerva"
	"aluna/minerva/embed"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/model"
	"aluna/minerva/rerank"
)

type Arm string
type Extractor string

const (
	ArmRaw    Arm = "raw"
	ArmMemory Arm = "memory"
	ArmHybrid Arm = "hybrid"

	ExtNone  Extractor = "none"
	ExtTerra Extractor = "terra"
	ExtLuna  Extractor = "luna"
)

// CellKey names one comparison cell.
type CellKey struct {
	Arm       Arm
	Extractor Extractor
}

// CalCells are the five cal cells; raw is shared (no extractor).
func CalCells() []CellKey {
	return []CellKey{{ArmRaw, ExtNone}, {ArmMemory, ExtTerra}, {ArmMemory, ExtLuna}, {ArmHybrid, ExtTerra}, {ArmHybrid, ExtLuna}}
}

// Valid reports whether the cell is a defined combination.
func (k CellKey) Valid() bool {
	switch k.Arm {
	case ArmRaw:
		return k.Extractor == ExtNone
	case ArmMemory, ArmHybrid:
		return k.Extractor == ExtTerra || k.Extractor == ExtLuna
	}
	return false
}

// ProfilePin is an exact settings identity: profile id and sha of the settings bytes.
type ProfilePin struct {
	ID          string
	SettingsSHA ident.SHA256
}

// ExtractionPin is the extraction coverage report of a memory store (empty for raw). Holes and
// PlanUnknown come from that report; "finished" does not mean every window applied.
type ExtractionPin struct {
	ConfigID, JobID string
	ReportSHA       ident.SHA256
	Holes           int
	PlanUnknown     bool
}

type GenerationPin struct {
	ID          string
	ManifestSHA ident.SHA256
}

// StoreBinding is the checkable input of Build and Verify. Embedder, Rerank and Search are the
// live adapters (never hashed); the pins are their recorded identities.
type StoreBinding struct {
	StorePath   string
	Auth        model.Auth // owner authority, used only to build
	SpaceID     string
	Scope       question.ScopeBinding
	SnapshotSHA ident.SHA256 // hash of the immutable pre-build copy
	Embedding   ProfilePin
	Reranker    ProfilePin
	Extraction  ExtractionPin
	Search      model.SearchProfile
	Embedder    embed.Embedder
	Rerank      rerank.Reranker
}

type StoreIndexIdentity struct {
	Split                               string
	Cell                                CellKey
	SnapshotSHA                         ident.SHA256
	LogicalSourceSHA                    ident.SHA256
	ScopeSHA                            ident.SHA256
	ExtractionConfigID, ExtractionJobID string
	ExtractionReportSHA                 ident.SHA256
	CorpusWM, ControlWM, MemoryWM       int64
	Evidence                            GenerationPin
	Belief                              *GenerationPin
	Holes                               int
	PlanUnknown                         bool
}

// ID is the stable identity of the whole record.
func (s StoreIndexIdentity) ID() ident.SHA256 { return "" }

// Service is the product API surface the store layer needs; *minerva.Service satisfies it.
type Service interface {
	BuildEvidenceIndex(ctx context.Context, auth model.Auth, req model.BuildRequest) (model.GenerationManifest, error)
	BuildBeliefIndex(ctx context.Context, auth model.Auth, req model.BuildRequest) (model.GenerationManifest, error)
	ActiveEvidenceGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error)
	ActiveBeliefGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error)
	PlanEvidenceIndex(ctx context.Context, auth model.Auth, space string, projection model.ProjectionProfile) (model.ChunkManifest, error)
	OpenSource(ctx context.Context, auth model.Auth, ref model.SourceRef) (model.Event, error)
}

var _ Service = (*minerva.Service)(nil)

var errNotImplemented = errors.New("not implemented")

// Open opens the bound store with the bound adapters.
func Open(ctx context.Context, b StoreBinding) (*minerva.Service, error) {
	return nil, errNotImplemented
}

// Build verifies the store holds exactly the scope's sources, then builds the indexes the cell
// needs (raw: evidence; memory: beliefs; hybrid: both) and returns the identity.
func Build(ctx context.Context, svc Service, b StoreBinding, k CellKey) (StoreIndexIdentity, error) {
	return StoreIndexIdentity{}, errNotImplemented
}

// Verify re-reads scope, source identity, watermarks and active generations; any difference
// from want is ident.CodeIdentityDrift (or CodeScopeMismatch for a foreign scope).
func Verify(ctx context.Context, svc Service, b StoreBinding, want StoreIndexIdentity) error {
	return errNotImplemented
}

// SameCorpus requires equal logical source and scope identities (raw vs Terra vs Luna).
func SameCorpus(ids ...StoreIndexIdentity) error { return errNotImplemented }
