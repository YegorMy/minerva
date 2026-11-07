// Package storage defines atomic persistence and detachable search contracts.
// Implementations must enforce current policy and deletion state before release.
package storage

import (
	"aluna/minerva/model"
	"context"
)

type Artifact struct {
	ID, SpaceID, Digest, Blob string
	Size                      int64
}
type Batch struct {
	Conversations []model.Conversation
	Events        []model.Event
}

type Repository interface {
	CheckArtifacts(context.Context, model.Auth, string, []Artifact) error
	BeginImport(context.Context, model.Auth, string, string, string, string, []Artifact) (string, error)
	CommitBatch(context.Context, model.Auth, string, string, Batch) (model.ImportReceipt, error)
	FinishImport(context.Context, model.Auth, string, string, string, int) error
	OpenEvent(context.Context, model.Auth, model.SourceRef) (model.Event, error)
	OpenSpan(context.Context, model.Auth, model.SpanRef) (model.SpanQuote, error)
	EventHead(context.Context, model.Auth, string) (model.EventRef, error)
	LookupOccurrence(context.Context, model.Auth, model.OccurrenceSelector) (model.SourceRef, error)
	ContextForConversation(context.Context, model.Auth, string) (model.Context, error)
	RootContext(context.Context, model.Auth) (model.Context, error)
	OpenConversation(context.Context, model.Auth, string) (model.Conversation, error)
	WriteMemory(context.Context, model.Auth, model.MemoryWrite) (model.Memory, error)
	MemoryHistory(context.Context, model.Auth, string) ([]model.Memory, error)
	DeleteArtifact(context.Context, model.Auth, string) (DeleteReceipt, error)
	Close() error
}

type SearchBackend interface {
	Search(context.Context, model.Auth, model.SearchQuery) (model.SearchPage, error)
	Rebuild(context.Context, model.Auth) error
}

// BackupBackend is optional: external persistence may supply its own implementation.
type BackupBackend interface {
	Backup(context.Context, model.Auth, string) error
}

// ExportBackend writes a versioned portable representation, not a DB backup.
type ExportBackend interface {
	Export(context.Context, model.Auth, string, string) error
}

type BlobStore interface {
	Put(context.Context, string, string, string) (string, error)
	Remove(string) error
}

type DeleteReceipt struct {
	ArtifactID     string `json:"artifact_id"`
	Events         int    `json:"events_denied"`
	Memories       int    `json:"memories_quarantined"`
	ServingDenied  bool   `json:"serving_denied"`
	PhysicalPurge  string `json:"physical_purge"`
	ExternalCopies string `json:"external_copies"`
}
