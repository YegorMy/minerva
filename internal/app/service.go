package app

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/source"
	"github.com/YegorMy/minerva/storage"
	"golang.org/x/sync/semaphore"
)

type Service struct {
	Repo           Repository
	Search         SearchBackend
	Blobs          BlobStore
	adapters       map[string]source.Adapter
	writes         *semaphore.Weighted // one importer/deleter, with cancelable waits
	sessionClasses map[string]map[string]classifiedFile
}

func New(repo Repository, search SearchBackend, blobs BlobStore, adapters ...source.Adapter) (*Service, error) {
	if repo == nil || search == nil || blobs == nil {
		return nil, fmt.Errorf("all storage components are required")
	}
	s := &Service{writes: semaphore.NewWeighted(1), Repo: repo, Search: search, Blobs: blobs, adapters: map[string]source.Adapter{}}
	for _, a := range adapters {
		if a == nil || a.ID() == "" {
			return nil, fmt.Errorf("invalid adapter")
		}
		if _, ok := s.adapters[a.ID()]; ok {
			return nil, fmt.Errorf("duplicate adapter %q", a.ID())
		}
		s.adapters[a.ID()] = a
	}
	return s, nil
}

func (s *Service) Adapter(provider string) (source.Adapter, error) {
	a, ok := s.adapters[provider]
	if !ok {
		return nil, fmt.Errorf("unsupported provider %q: %w", provider, model.ErrInvalid)
	}
	return a, nil
}

func (s *Service) Delete(ctx context.Context, auth model.Auth, id string) (DeleteReceipt, error) {
	if err := s.writes.Acquire(ctx, 1); err != nil {
		return DeleteReceipt{}, err
	}
	defer s.writes.Release(1)
	return s.Repo.DeleteArtifact(ctx, auth, id)
}

func (s *Service) RecoverImport(ctx context.Context, auth model.Auth, space, runID, completedRunID string) (model.ImportRecoveryReceipt, error) {
	if err := s.writes.Acquire(ctx, 1); err != nil {
		return model.ImportRecoveryReceipt{}, err
	}
	defer s.writes.Release(1)
	return s.Repo.RecoverImport(ctx, auth, space, runID, completedRunID)
}

func (s *Service) Import(ctx context.Context, auth model.Auth, provider, origin, space string, snapshot source.Snapshot) (receipt model.ImportReceipt, err error) {
	if err := s.writes.Acquire(ctx, 1); err != nil {
		return receipt, err
	}
	defer s.writes.Release(1)
	return s.importSnapshot(ctx, s.Repo, auth, provider, origin, space, snapshot, false, nil)
}

func (s *Service) importSnapshot(ctx context.Context, w storage.ImportWriter, auth model.Auth, provider, origin, space string, snapshot source.Snapshot, syncing bool, next *source.JSONLPosition) (receipt model.ImportReceipt, err error) {
	if err := policy.Check(auth, space, true); err != nil {
		return receipt, err
	}
	if strings.TrimSpace(origin) == "" || len(origin) > 256 || len(space) > 256 {
		return receipt, model.ErrInvalid
	}
	a, err := s.Adapter(provider)
	if err != nil {
		return receipt, err
	}
	if provider == "aluna" && len(snapshot.Files) == 0 {
		return model.ImportReceipt{Provider: provider, Status: "empty", Warnings: len(snapshot.Warnings)}, nil
	}
	manifest, err := source.Inspect(ctx, a, snapshot)
	if err != nil {
		return receipt, err
	}
	if syncing && provider == "opencode" && manifest.Files != len(snapshot.Files) {
		return receipt, fmt.Errorf("sync selection contains an unsupported SQLite database; select an OpenCode database explicitly")
	}
	if len(snapshot.Files) == 0 || snapshot.Fingerprint == "" {
		return receipt, model.ErrInvalid
	}
	artifacts := make([]Artifact, 0, len(snapshot.Files))
	byFile := map[string]string{}
	for _, f := range snapshot.Files {
		id := Identity("art", space, f.SHA256)
		artifacts = append(artifacts, Artifact{ID: id, SpaceID: space, Digest: f.SHA256, Size: f.Size})
		byFile[f.Path] = id
	}
	if err := w.CheckArtifacts(ctx, auth, space, artifacts); err != nil {
		return receipt, err
	}
	if syncing {
		// Keep new bytes in the private capture until all records pass canonical
		// validation. References are invisible until the sync transaction commits.
		blobs, ok := s.Blobs.(interface {
			Reference(string, string) (string, error)
		})
		if !ok {
			return receipt, fmt.Errorf("blob store does not support atomic sync")
		}
		for i, f := range snapshot.Files {
			artifacts[i].Blob, err = blobs.Reference(space, f.SHA256)
			if err != nil {
				return receipt, err
			}
		}
	} else if err := s.storeFiles(ctx, space, snapshot, artifacts); err != nil {
		return receipt, err
	}
	run, err := w.BeginImport(ctx, auth, space, provider, origin, snapshot.Fingerprint+";adapter="+manifest.Version, artifacts)
	if err != nil {
		return receipt, err
	}
	receipt = model.ImportReceipt{RunID: run, Provider: provider, Status: "running", TextCoverage: manifest.TextCoverage}
	for _, d := range manifest.Warnings {
		if !source.Informational(d.Code) {
			receipt.Warnings++
		}
	}
	defer func() {
		status := "completed"
		if err != nil {
			status = "failed"
		}
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		finishErr := w.FinishImport(finishCtx, auth, run, space, status, receipt.Warnings)
		receipt.Status = status
		if finishErr != nil && err == nil {
			err = finishErr
			receipt.Status = "failed"
		}
	}()
	stream, err := a.Open(ctx, snapshot, source.Checkpoint{})
	if err != nil {
		return receipt, err
	}
	defer stream.Close()
	importProgress := source.Progress{Phase: source.Importing}
	source.ReportProgress(ctx, importProgress)
	batch := Batch{}
	batchBytes := 0
	flush := func() error {
		if len(batch.Conversations) == 0 && len(batch.Events) == 0 {
			return nil
		}
		r, e := w.CommitBatch(ctx, auth, run, space, batch)
		if e != nil {
			return e
		}
		receipt.Created += r.Created
		receipt.Revised += r.Revised
		receipt.Unchanged += r.Unchanged
		importProgress.Records = int64(receipt.Created + receipt.Revised + receipt.Unchanged)
		source.ReportProgress(ctx, importProgress)
		batch = Batch{}
		batchBytes = 0
		return nil
	}
	for {
		r, e := stream.Next(ctx)
		if e == io.EOF {
			break
		}
		if e != nil {
			return receipt, e
		}
		importProgress.File = r.File
		count := 0
		if r.Conversation != nil {
			count++
		}
		if r.Event != nil {
			count++
		}
		if r.Warning != nil {
			count++
		}
		if count != 1 {
			return receipt, fmt.Errorf("adapter emitted invalid record: %w", model.ErrInvalid)
		}
		if r.Warning != nil {
			receipt.Warnings++
			continue
		}
		if r.Conversation != nil {
			c := r.Conversation
			if c.Key == "" {
				return receipt, model.ErrInvalid
			}
			parent := ""
			if c.ParentKey != "" {
				parent = ConversationID(space, provider, origin, c.ParentKey)
			}
			leaf := ""
			if c.ActiveLeafKey != "" {
				leaf = EventID(space, provider, origin, c.Key, c.ActiveLeafKey)
			}
			batch.Conversations = append(batch.Conversations, model.Conversation{ID: ConversationID(space, provider, origin, c.Key), SpaceID: space, Provider: provider, Origin: origin, ExternalID: c.Key, Title: c.Title, ParentID: parent, ActiveLeafEventID: leaf, Workspace: c.Workspace})
		} else {
			e := r.Event
			artifact, ok := byFile[r.File]
			if !ok || e.Key == "" || e.ConversationKey == "" || r.Locator == "" {
				return receipt, fmt.Errorf("invalid source anchor: %w", model.ErrInvalid)
			}
			if err := model.CheckEventTime(e.OccurredAt, e.SourceTime); err != nil {
				return receipt, err
			}
			size := len(e.Raw)
			for _, p := range e.Parts {
				size += len(p.Raw) + len(p.Text)
			}
			if size > source.MaxRecordBytes*4 {
				return receipt, fmt.Errorf("canonical event exceeds byte budget")
			}
			if batchBytes+size > 4<<20 {
				if err := flush(); err != nil {
					return receipt, err
				}
			}
			parent := ""
			if e.ParentKey != "" {
				parent = EventID(space, provider, origin, e.ConversationKey, e.ParentKey)
			}
			batch.Events = append(batch.Events, model.Event{ID: EventID(space, provider, origin, e.ConversationKey, e.Key), ConversationID: ConversationID(space, provider, origin, e.ConversationKey), ExternalID: e.Key, ParentID: parent, Ordinal: e.Ordinal, Role: e.Role, Kind: e.Kind, OccurredAt: e.OccurredAt, SourceTime: e.SourceTime, Parts: e.Parts, Author: e.Author, Raw: e.Raw, ArtifactID: artifact, Locator: r.File + "#" + r.Locator})
			batchBytes += size
		}
		if len(batch.Events)+len(batch.Conversations) >= 100 {
			if err := flush(); err != nil {
				return receipt, err
			}
		}
	}
	if err := flush(); err != nil {
		return receipt, err
	}
	if next != nil {
		parser, ok := stream.(source.JSONLStream)
		if !ok {
			return receipt, fmt.Errorf("adapter has no JSONL continuation")
		}
		*next, err = parser.JSONLPosition()
		if err != nil {
			return receipt, err
		}
	}
	if syncing {
		if err := s.storeFiles(ctx, space, snapshot, artifacts); err != nil {
			return receipt, err
		}
	}
	return receipt, nil
}

func (s *Service) storeFiles(ctx context.Context, space string, snapshot source.Snapshot, artifacts []Artifact) error {
	storeProgress := source.Progress{Phase: source.Storing, FilesTotal: int64(len(snapshot.Files))}
	for _, f := range snapshot.Files {
		storeProgress.BytesTotal += f.Size
	}
	source.ReportProgress(ctx, storeProgress)
	for i, f := range snapshot.Files {
		storeProgress.File = f.Path
		source.ReportProgress(ctx, storeProgress)
		p, err := snapshot.Path(f)
		if err != nil {
			return err
		}
		ref, err := s.Blobs.Put(ctx, space, f.SHA256, p)
		if err != nil {
			return err
		}
		if artifacts[i].Blob != "" && artifacts[i].Blob != ref {
			return fmt.Errorf("blob reference changed during sync")
		}
		artifacts[i].Blob = ref
		storeProgress.FilesDone = int64(i + 1)
		storeProgress.BytesDone += f.Size
		source.ReportProgress(ctx, storeProgress)
	}
	return nil
}

// OpenSpan returns the exact quoted bytes of one event revision part.
func (s *Service) OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error) {
	return s.Repo.OpenSpan(ctx, auth, ref)
}

// LookupCurrent resolves provider keys to the event's current revision using
// the same deterministic identities the importer assigns.
func (s *Service) LookupCurrent(ctx context.Context, auth model.Auth, k model.LookupKey) (model.EventRef, error) {
	if k.Provider == "" || k.Origin == "" || k.Space == "" || k.ConversationExternalID == "" || k.EventExternalID == "" {
		return model.EventRef{}, model.ErrInvalid
	}
	return s.Repo.EventHead(ctx, auth, EventID(k.Space, k.Provider, k.Origin, k.ConversationExternalID, k.EventExternalID))
}

// LookupOccurrence resolves an artifact digest and locator to the exact
// revision recorded for that occurrence, never to the current revision.
func (s *Service) LookupOccurrence(ctx context.Context, auth model.Auth, sel model.OccurrenceSelector) (model.SourceRef, error) {
	return s.Repo.LookupOccurrence(ctx, auth, sel)
}

func (s *Service) ContextForConversation(ctx context.Context, auth model.Auth, conversationID string) (model.Context, error) {
	return s.Repo.ContextForConversation(ctx, auth, conversationID)
}

func (s *Service) RootContext(ctx context.Context, auth model.Auth) (model.Context, error) {
	return s.Repo.RootContext(ctx, auth)
}

func (s *Service) OpenConversation(ctx context.Context, auth model.Auth, id string) (model.Conversation, error) {
	return s.Repo.OpenConversation(ctx, auth, id)
}
