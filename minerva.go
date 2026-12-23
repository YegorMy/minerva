// Package minerva provides local, model-independent evidence and knowledge storage.
// Auth values are trusted capabilities: this library is not a sandbox for hostile
// code in the same process. Remote authentication is intentionally not provided.
package minerva

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/adapters/chatgpt"
	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/internal/adapters/codex"
	"github.com/YegorMy/minerva/internal/adapters/opencode"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/rerank"
	"github.com/YegorMy/minerva/source"
	"github.com/YegorMy/minerva/storage"
)

type Service struct {
	core     *app.Service
	gate     policy.Gate
	engine   *retrieval.Engine
	beliefs  storage.BeliefWriter
	reader   storage.BeliefStore
	projects model.ProjectMap
}

var _ retrieval.EvidenceReader = (*Service)(nil)

type config struct {
	gate              policy.Gate
	embedder          embed.Embedder
	reranker          rerank.Reranker
	searchProfile     model.SearchProfile
	observeCandidates func([]model.SpanRef)
	projects          model.ProjectMap
}
type Option func(*config) error

// WithProjectMap attaches an owner-declared map to metadata node reads only.
// It performs no filesystem lookup and does not change canonical source data.
func WithProjectMap(m model.ProjectMap) Option {
	return func(c *config) error {
		if err := m.Validate(); err != nil {
			return err
		}
		c.projects = m
		c.projects.Projects = append([]model.Project(nil), m.Projects...)
		for i := range c.projects.Projects {
			p := &c.projects.Projects[i]
			p.Aliases = append([]model.ProjectAlias(nil), p.Aliases...)
			p.SourceIDs = append([]string(nil), p.SourceIDs...)
		}
		return nil
	}
}

// WithPolicyGate adds a host safety gate after the local capability ceiling.
// The gate must not call back into the same Service (authorization is synchronous).
func WithPolicyGate(g policy.Gate) Option {
	return func(c *config) error {
		if g == nil {
			return fmt.Errorf("policy gate must not be nil")
		}
		c.gate = g
		return nil
	}
}

// WithEmbedder injects the embedding adapter used by vector evidence and belief indexes.
// Without it, lexical and exact evidence search work and the vector route is
// reported unavailable.
func WithEmbedder(e embed.Embedder) Option {
	return func(c *config) error {
		if e == nil {
			return fmt.Errorf("embedder must not be nil")
		}
		c.embedder = e
		return nil
	}
}

// WithReranker binds a reranker and its fixed candidate policy to the configured
// embedder. Both profile IDs must match. Validation finishes before storage is
// opened, regardless of option order. SearchEvidence and Recall use this binding only
// for an explicit rerank strategy; auto never selects reranking.
func WithReranker(r rerank.Reranker, p model.SearchProfile) Option {
	return func(c *config) error {
		if r == nil {
			return fmt.Errorf("reranker must not be nil: %w", model.ErrInvalid)
		}
		c.reranker, c.searchProfile = r, p
		return nil
	}
}

// WithRerankObserver reports the exact authorized spans submitted to the
// reranker by SearchEvidence, even if its call fails. Recall does not call this
// span-only observer. No query or document text is exposed. The
// observer runs synchronously after the call and before the final current check;
// it must be concurrency safe and must not call back into this Service.
func WithRerankObserver(observe func([]model.SpanRef)) Option {
	return func(c *config) error {
		if observe == nil {
			return fmt.Errorf("rerank observer must not be nil: %w", model.ErrInvalid)
		}
		c.observeCandidates = observe
		return nil
	}
}

func openConfig(options []Option) (config, error) {
	c := config{}
	for _, option := range options {
		if option == nil {
			return c, fmt.Errorf("nil option")
		}
		if err := option(&c); err != nil {
			return c, err
		}
	}
	if c.reranker != nil {
		if err := retrieval.ValidateRerankBinding(c.embedder, c.reranker, c.searchProfile); err != nil {
			return c, err
		}
	} else if c.observeCandidates != nil {
		return c, fmt.Errorf("rerank observer requires reranker: %w", model.ErrInvalid)
	}
	return c, nil
}

// Open uses the bundled SQLite/FTS5/blob implementation and all bundled adapters.
func Open(ctx context.Context, dataDir string, options ...Option) (*Service, error) {
	c, err := openConfig(options)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(dataDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("data directory must not be a symlink")
	}
	blobs, err := blobfs.New(filepath.Join(dataDir, "blobs"))
	if err != nil {
		return nil, err
	}
	repo, err := sqlite.Open(ctx, dataDir, blobs, c.gate)
	if err != nil {
		return nil, err
	}
	s, err := New(repo, repo, blobs, opencode.New(), codex.New(), claude.New(), chatgpt.New(), aluna.New())
	if err != nil {
		repo.Close()
		return nil, err
	}
	s.gate = c.gate
	s.projects = c.projects
	s.engine = retrieval.New(repo, s, c.embedder)
	if c.reranker != nil {
		s.engine, err = retrieval.NewWithReranker(repo, s, c.embedder, c.reranker, c.searchProfile, c.observeCandidates)
		if err != nil {
			repo.Close()
			return nil, err
		}
	}
	return s, nil
}

// New permits explicit substitution of persistence, search, and source adapters.
// New has no embedder: retrieval is wired when repo implements storage.IndexStore.
// Belief retrieval additionally requires BeliefIndexSource and BeliefStore; without an
// embedder, lexical routes work and evidence also has its canonical exact route.
func New(repo storage.Repository, search storage.SearchBackend, blobs storage.BlobStore, adapters ...source.Adapter) (*Service, error) {
	core, err := app.New(repo, search, blobs, adapters...)
	if err != nil {
		return nil, err
	}
	s := &Service{core: core}
	if w, ok := repo.(storage.BeliefWriter); ok {
		s.beliefs = w
	}
	if r, ok := repo.(storage.BeliefStore); ok {
		s.reader = r
	}
	if store, ok := repo.(storage.IndexStore); ok {
		s.engine = retrieval.New(store, s, nil)
	}
	return s, nil
}

// BuildEvidenceIndex builds and publishes a lexical or vector evidence index
// generation. It requires owner authority (index.rebuild). An empty
// req.Projection selects the pinned default projection. A vector build needs an
// embedder injected with WithEmbedder.
func (s *Service) BuildEvidenceIndex(ctx context.Context, auth model.Auth, req model.BuildRequest) (model.GenerationManifest, error) {
	if s.engine == nil {
		return model.GenerationManifest{}, fmt.Errorf("evidence index unavailable: %w", model.ErrInvalid)
	}
	return s.engine.Build(ctx, auth, req)
}

// VerifyEvidenceManifest independently checks the active source index receipt.
func (s *Service) VerifyEvidenceManifest(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (int64, error) {
	if s.engine == nil {
		return 0, model.ErrInvalid
	}
	return s.engine.VerifyManifest(ctx, auth, space, kind)
}

// ActiveEvidenceGeneration returns the active index generation of space and kind, or an
// error wrapping model.ErrNotFound when none is active. Pass its ID as
// BuildRequest.ExpectedActive to replace it; an empty ExpectedActive asserts that none
// exists. Access control is enforced by the index store.
func (s *Service) ActiveEvidenceGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error) {
	if s.engine == nil {
		return model.GenerationManifest{}, fmt.Errorf("evidence index unavailable: %w", model.ErrInvalid)
	}
	return s.engine.ActiveGeneration(ctx, auth, space, kind)
}

// HasEvidenceSources checks for a current source event without reading its text.
func (s *Service) HasEvidenceSources(ctx context.Context, auth model.Auth, space string) (bool, error) {
	store, ok := s.core.Repo.(storage.IndexStore)
	if !ok {
		return false, model.ErrInvalid
	}
	batch, err := store.ScanSources(ctx, auth, space, model.SourceCursor{}, model.ScanLimits{MaxItems: 1, MaxBytes: 1})
	return len(batch.Items) != 0, err
}

// PlanEvidenceIndex returns the v3 bucketed SHA-256 and count a build of space
// under projection would produce, without embedding, registering profiles or
// writing an index. An empty projection selects the pinned default, as in Build.
// Pass the manifest's SHA256 as BuildRequest.ExpectedManifestSHA256 to make a
// build refuse to publish anything else.
func (s *Service) PlanEvidenceIndex(ctx context.Context, auth model.Auth, space string, projection model.ProjectionProfile) (model.ChunkManifestSummary, error) {
	if s.engine == nil {
		return model.ChunkManifestSummary{}, fmt.Errorf("evidence index unavailable: %w", model.ErrInvalid)
	}
	return s.engine.Manifest(ctx, auth, space, projection)
}

// InspectEvidenceChunks returns the legacy v1, DocumentID-sorted inventory for
// explicit scope inspection. It is bounded to 100,000 descriptors / 64 MiB of JSON;
// use PlanEvidenceIndex for builds of larger stores. It never returns source text.
func (s *Service) InspectEvidenceChunks(ctx context.Context, auth model.Auth, space string, projection model.ProjectionProfile) (model.ChunkManifest, error) {
	if s.engine == nil {
		return model.ChunkManifest{}, fmt.Errorf("evidence index unavailable: %w", model.ErrInvalid)
	}
	return s.engine.InspectChunks(ctx, auth, space, projection)
}

// SearchEvidence selects and ranks evidence routes. Hits carry span refs
// and route provenance but no text; open quotes with OpenSpan. Provider and
// Role filters and continuation are rejected in M0b. Output budgets count UTF-8
// bytes (utf8-bytes@1). A failed or unavailable route is reported in Coverage
// and does not hide hits from other routes in hybrid search. Explicit rerank
// strategies require every selected route and return empty hits on failure.
func (s *Service) SearchEvidence(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest) (model.SearchEvidenceResult, error) {
	if s.engine == nil {
		return model.SearchEvidenceResult{}, fmt.Errorf("evidence index unavailable: %w", model.ErrInvalid)
	}
	return s.engine.Search(ctx, auth, req)
}

func (s *Service) Close() error { return s.core.Repo.Close() }

func (s *Service) InspectPath(ctx context.Context, provider, path string) (source.Manifest, error) {
	a, err := s.core.Adapter(provider)
	if err != nil {
		return source.Manifest{}, err
	}
	snapshot, cleanup, err := source.Capture(ctx, path, provider)
	if err != nil {
		return source.Manifest{}, err
	}
	defer cleanup()
	return source.Inspect(ctx, a, snapshot)
}

func (s *Service) ImportPath(ctx context.Context, auth model.Auth, provider, origin, space, path string) (model.ImportReceipt, error) {
	if err := policy.Authorize(ctx, s.gate, policy.Request{Auth: auth, SpaceID: space, Operation: policy.SourceIngest}); err != nil {
		return model.ImportReceipt{}, err
	}
	if _, err := s.core.Adapter(provider); err != nil {
		return model.ImportReceipt{}, err
	}
	snapshot, cleanup, err := source.Capture(ctx, path, provider)
	if err != nil {
		return model.ImportReceipt{}, err
	}
	defer cleanup()
	return s.core.Import(ctx, auth, provider, origin, space, snapshot)
}

// SyncOnce imports a selected local file or directory. Only newline-terminated
// JSONL records and committed SQLite rows take part in the input fingerprint.
func (s *Service) SyncOnce(ctx context.Context, auth model.Auth, provider, origin, space, path string) (model.ImportReceipt, error) {
	return s.SyncOnceMode(ctx, auth, provider, origin, space, path, model.SyncManual)
}

// SyncOnceMode performs a single manual, polling or verification pass.
func (s *Service) SyncOnceMode(ctx context.Context, auth model.Auth, provider, origin, space, path string, mode model.SyncMode) (model.ImportReceipt, error) {
	return s.SyncOnceWithOptions(ctx, auth, provider, origin, space, path, model.SyncOptions{Mode: mode})
}

// SyncOnceWithOptions applies the requested file scope to one synchronization pass.
func (s *Service) SyncOnceWithOptions(ctx context.Context, auth model.Auth, provider, origin, space, path string, opts model.SyncOptions) (model.ImportReceipt, error) {
	if opts.Mode == "" {
		opts.Mode = model.SyncManual
	}
	if err := policy.Authorize(ctx, s.gate, policy.Request{Auth: auth, SpaceID: space, Operation: policy.SourceIngest}); err != nil {
		return model.ImportReceipt{}, err
	}
	if !opts.Mode.Valid() || strings.TrimSpace(origin) == "" || len(origin) > 256 || len(space) > 256 || strings.TrimSpace(path) == "" {
		return model.ImportReceipt{}, model.ErrInvalid
	}
	return s.core.SyncOnce(ctx, auth, provider, origin, space, path, opts)
}

func (s *Service) ImportSnapshot(ctx context.Context, auth model.Auth, provider, origin, space string, snapshot source.Snapshot) (model.ImportReceipt, error) {
	return s.core.Import(ctx, auth, provider, origin, space, snapshot)
}

// RecoverImport acknowledges an interrupted import only after a later complete
// replay of the same captured bytes and adapter. Requires owner authority.
// The original run becomes recovered, with its partial counters preserved.
func (s *Service) RecoverImport(ctx context.Context, auth model.Auth, space, runID, completedRunID string) (model.ImportRecoveryReceipt, error) {
	return s.core.RecoverImport(ctx, auth, space, runID, completedRunID)
}
func (s *Service) OpenSource(ctx context.Context, auth model.Auth, ref model.SourceRef) (model.Event, error) {
	return s.core.Repo.OpenEvent(ctx, auth, ref)
}

// OpenSpan returns the exact text of a SpanRef from its own revision, subject
// to the current access and deletion state.
func (s *Service) OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error) {
	return s.core.OpenSpan(ctx, auth, ref)
}

// LookupCurrent maps provider keys to an event and its current revision.
func (s *Service) LookupCurrent(ctx context.Context, auth model.Auth, k model.LookupKey) (model.EventRef, error) {
	return s.core.LookupCurrent(ctx, auth, k)
}

// LookupOccurrence maps an artifact content digest and locator to the revision
// recorded for that occurrence. It never falls back to the current revision.
func (s *Service) LookupOccurrence(ctx context.Context, auth model.Auth, sel model.OccurrenceSelector) (model.SourceRef, error) {
	return s.core.LookupOccurrence(ctx, auth, sel)
}

func (s *Service) ContextForConversation(ctx context.Context, auth model.Auth, conversationID string) (model.Context, error) {
	return s.core.ContextForConversation(ctx, auth, conversationID)
}

// OpenConversation returns stored conversation metadata (no transcript content).
func (s *Service) OpenConversation(ctx context.Context, auth model.Auth, conversationID string) (model.Conversation, error) {
	return s.core.OpenConversation(ctx, auth, conversationID)
}

func (s *Service) RootContext(ctx context.Context, auth model.Auth) (model.Context, error) {
	return s.core.RootContext(ctx, auth)
}
func (s *Service) SearchSources(ctx context.Context, auth model.Auth, q model.SearchQuery) (model.SearchPage, error) {
	return s.core.Search.Search(ctx, auth, q)
}

func (s *Service) SourceAround(ctx context.Context, auth model.Auth, r model.SourceAroundRequest) (model.SourcePage, error) {
	return s.core.Repo.SourceAround(ctx, auth, r)
}

func (s *Service) SourceTimeline(ctx context.Context, auth model.Auth, r model.SourceTimelineRequest) (model.SourcePage, error) {
	return s.core.Repo.SourceTimeline(ctx, auth, r)
}

// Remember writes one belief revision (policy MemoryWrite). See storage.BeliefWriter for the
// idempotency, CAS and correction-guard contract: a write overlapping an unacknowledged
// correction is stored as candidate and the receipt's ForcedCandidate names the corrections.
func (s *Service) Remember(ctx context.Context, auth model.Auth, w model.BeliefWrite) (model.BeliefReceipt, error) {
	if s.beliefs == nil {
		return model.BeliefReceipt{}, fmt.Errorf("belief store unavailable: %w", model.ErrInvalid)
	}
	if err := policy.Authorize(ctx, s.gate, policy.Request{Auth: auth, Operation: policy.MemoryWrite, SpaceID: w.SpaceID, ObjectID: w.ID}); err != nil {
		return model.BeliefReceipt{}, err
	}
	return s.beliefs.Remember(ctx, auth, w)
}

// MemoryWatermarks returns the current monotonic memory and control counters of space, so a
// caller can tell whether canonical memory moved since an index generation was built.
func (s *Service) MemoryWatermarks(ctx context.Context, auth model.Auth, space string) (memory, control int64, err error) {
	src, ok := s.reader.(storage.BeliefIndexSource)
	if !ok {
		return 0, 0, fmt.Errorf("memory watermarks unavailable: %w", model.ErrInvalid)
	}
	return src.MemoryWatermarks(ctx, auth, space)
}

// Revise stores an immutable correction and its writes atomically (policy MemoryWrite).
func (s *Service) Revise(ctx context.Context, auth model.Auth, r model.ReviseRequest) (model.CorrectionReceipt, error) {
	if s.beliefs == nil {
		return model.CorrectionReceipt{}, fmt.Errorf("belief store unavailable: %w", model.ErrInvalid)
	}
	if err := policy.Authorize(ctx, s.gate, policy.Request{Auth: auth, Operation: policy.MemoryWrite, SpaceID: r.SpaceID}); err != nil {
		return model.CorrectionReceipt{}, err
	}
	return s.beliefs.Revise(ctx, auth, r)
}

// OpenMemory returns exactly the requested belief or correction revision with freshness computed
// now (policy MemoryHistory, applied by the store against the ref's own space; the space of a ref
// is not known here, and an unknown or foreign ref is ErrDenied). Unavailable and unverified
// results carry no text.
func (s *Service) OpenMemory(ctx context.Context, auth model.Auth, ref model.MemoryRef) (model.MemoryView, error) {
	if s.reader == nil {
		return model.MemoryView{}, fmt.Errorf("belief store unavailable: %w", model.ErrInvalid)
	}
	return s.reader.OpenMemory(ctx, auth, ref)
}

// BeliefHistory returns every revision of a belief (policy MemoryHistory plus the transitive
// source-root protection of the store).
func (s *Service) BeliefHistory(ctx context.Context, auth model.Auth, id string) ([]model.Belief, error) {
	if s.reader == nil {
		return nil, fmt.Errorf("belief store unavailable: %w", model.ErrInvalid)
	}
	return s.reader.BeliefHistory(ctx, auth, id)
}

// Evidence pages the deterministic walk from an exact belief revision to its source supports
// (policy MemoryHistory; every quote additionally passes SourceRead on its event).
func (s *Service) Evidence(ctx context.Context, auth model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error) {
	if s.reader == nil {
		return model.EvidenceResult{}, fmt.Errorf("belief store unavailable: %w", model.ErrInvalid)
	}
	return s.reader.Evidence(ctx, auth, req)
}

func (s *Service) DeleteArtifact(ctx context.Context, auth model.Auth, id string) (storage.DeleteReceipt, error) {
	return s.core.Delete(ctx, auth, id)
}
func (s *Service) RebuildIndex(ctx context.Context, auth model.Auth) error {
	return s.core.Search.Rebuild(ctx, auth)
}
