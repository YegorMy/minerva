package store

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/model"
)

// ID is the stable identity of the whole record.
func (s StoreIndexIdentity) ID() ident.SHA256 {
	bel := ""
	if s.Belief != nil {
		bel = s.Belief.ID + "|" + string(s.Belief.ManifestSHA)
	}
	h, _ := ident.HashArray("g3-store-index/1", s.Split, string(s.Cell.Arm), string(s.Cell.Extractor), string(s.SnapshotSHA), string(s.LogicalSourceSHA), string(s.ScopeSHA), string(s.RuntimeSHA),
		s.ExtractionConfigID, s.ExtractionJobID, string(s.ExtractionReportSHA), i64(s.CorpusWM), i64(s.ControlWM), i64(s.MemoryWM),
		s.Evidence.ID, string(s.Evidence.ManifestSHA), bel, strconv.Itoa(s.Holes), strconv.FormatBool(s.PlanUnknown))
	return h
}

func i64(n int64) string { return strconv.FormatInt(n, 10) }

// Open opens the bound store with the bound adapters.
func Open(ctx context.Context, b StoreBinding) (*minerva.Service, error) {
	if b.StorePath == "" || b.SpaceID == "" {
		return nil, ident.Fail(ident.CodeUsage, "store binding")
	}
	var opts []minerva.Option
	if b.Embedder != nil {
		opts = append(opts, minerva.WithEmbedder(b.Embedder))
	}
	if b.Rerank != nil {
		opts = append(opts, minerva.WithReranker(b.Rerank, b.Search))
	}
	return minerva.Open(ctx, b.StorePath, opts...)
}

// genPin hashes the immutable facts of a generation manifest.
func genPin(m model.GenerationManifest) GenerationPin {
	ptr := func(p *int64) string {
		if p == nil {
			return "-"
		}
		return i64(*p)
	}
	h, _ := ident.HashArray("g3-generation/1", m.ID, string(m.Kind), m.State, m.ProjectionProfileID, m.EmbeddingProfileID,
		i64(m.CorpusWatermark), i64(m.ControlWatermark), i64(m.MemoryWatermark), ptr(m.Documents), ptr(m.Vectors))
	return GenerationPin{ID: m.ID, ManifestSHA: h}
}

// runtimeSHA hashes the exact runtime pins: embedding and reranker profile ids and settings
// bytes, and the search profile.
func runtimeSHA(b StoreBinding) ident.SHA256 {
	sp, _ := json.Marshal(b.Search)
	h, _ := ident.HashArray("g3-runtime/1", b.Embedding.ID, string(b.Embedding.SettingsSHA), b.Reranker.ID, string(b.Reranker.SettingsSHA), string(sp))
	return h
}

func eventTime(t *time.Time) string {
	if t == nil {
		return "unknown"
	}
	return "instant:" + strconv.FormatInt(t.UTC().UnixNano(), 10)
}

type observation struct {
	logical          ident.SHA256
	corpus, control  int64
	memory           int64
	events           int
	conversationsSet []string
}

// observe reads the canonical source identity and proves the store holds exactly the scope.
func observe(ctx context.Context, svc Service, b StoreBinding) (observation, error) {
	if !b.Scope.ScopeSHA.Valid() || len(b.Scope.Conversations) == 0 {
		return observation{}, ident.Fail(ident.CodeScopeMismatch, "binding")
	}
	m, err := svc.InspectEvidenceChunks(ctx, b.Auth, b.SpaceID, model.ProjectionProfile{})
	if err != nil {
		return observation{}, ident.Fail(ident.CodeUnreadable, "source manifest")
	}
	parts := make([]string, 0, len(m.Chunks)+1)
	parts = append(parts, m.Projection.ID)
	conv := map[string]bool{}
	seen := map[model.SourceRef]bool{}
	for _, c := range m.Chunks {
		parts = append(parts, c.DocumentID)
		for _, sp := range c.SourceSpans {
			ref := model.SourceRef{EventID: sp.EventID, Revision: sp.Revision}
			if seen[ref] {
				continue
			}
			seen[ref] = true
			ev, err := svc.OpenSource(ctx, b.Auth, ref)
			if err != nil {
				return observation{}, ident.Fail(ident.CodeUnreadable, "source event")
			}
			conv[ev.ConversationID] = true
			parts = append(parts, "event|"+ev.Role+"|"+ev.Kind+"|"+eventTime(ev.OccurredAt))
		}
	}
	got := make([]string, 0, len(conv))
	for id := range conv {
		got = append(got, id)
	}
	sort.Strings(got)
	want := append([]string(nil), b.Scope.Conversations...)
	sort.Strings(want)
	if len(got) != len(want) {
		return observation{}, ident.Fail(ident.CodeScopeMismatch, "sources")
	}
	for i := range got {
		if got[i] != want[i] {
			return observation{}, ident.Fail(ident.CodeScopeMismatch, "sources")
		}
	}
	logical, err := ident.HashArray("g3-logical-source/2", parts...)
	if err != nil {
		return observation{}, err
	}
	mem, _, err := svc.MemoryWatermarks(ctx, b.Auth, b.SpaceID)
	if err != nil {
		return observation{}, ident.Fail(ident.CodeUnreadable, "memory watermark")
	}
	return observation{logical: logical, corpus: m.CorpusWatermark, control: m.ControlWatermark, memory: mem, events: len(seen), conversationsSet: got}, nil
}

func beliefKind(k model.GenerationKind) bool { return k == model.GenerationBeliefVector }

func needsEvidence(k CellKey) bool { return k.Arm == ArmRaw || k.Arm == ArmHybrid }
func needsBeliefs(k CellKey) bool  { return k.Arm == ArmMemory || k.Arm == ArmHybrid }

func checkPins(b StoreBinding, k CellKey) error {
	if !k.Valid() {
		return ident.Fail(ident.CodeUsage, "cell")
	}
	e := b.Extraction
	empty := e.ConfigID == "" && e.JobID == "" && e.ReportSHA == "" && e.Holes == 0 && !e.PlanUnknown
	if k.Arm == ArmRaw && !empty {
		return ident.Fail(ident.CodeUsage, "raw cell takes no extraction")
	}
	if k.Arm != ArmRaw && (e.ConfigID == "" || e.JobID == "" || !e.ReportSHA.Valid() || e.Holes < 0) {
		return ident.Fail(ident.CodeUsage, "extraction pin")
	}
	if !b.SnapshotSHA.Valid() {
		return ident.Fail(ident.CodeHashMismatch, "snapshot")
	}
	return nil
}

// Build verifies the store holds exactly the scope's sources, then builds the indexes the cell
// needs (raw: evidence; memory: beliefs; hybrid: both) and returns the identity.
func Build(ctx context.Context, svc Service, b StoreBinding, k CellKey) (StoreIndexIdentity, error) {
	if err := checkPins(b, k); err != nil {
		return StoreIndexIdentity{}, err
	}
	obs, err := observe(ctx, svc, b)
	if err != nil {
		return StoreIndexIdentity{}, err
	}
	id := StoreIndexIdentity{Split: b.Scope.Split, Cell: k, SnapshotSHA: b.SnapshotSHA, LogicalSourceSHA: obs.logical, ScopeSHA: b.Scope.ScopeSHA, RuntimeSHA: runtimeSHA(b),
		CorpusWM: obs.corpus, ControlWM: obs.control, ExtractionConfigID: b.Extraction.ConfigID, ExtractionJobID: b.Extraction.JobID,
		ExtractionReportSHA: b.Extraction.ReportSHA, Holes: b.Extraction.Holes, PlanUnknown: b.Extraction.PlanUnknown}
	if needsEvidence(k) {
		g, err := ensure(ctx, b, model.GenerationVector, obs, svc.ActiveEvidenceGeneration, svc.BuildEvidenceIndex)
		if err != nil {
			return StoreIndexIdentity{}, err
		}
		id.Evidence = genPin(g)
	}
	if needsBeliefs(k) {
		g, err := ensure(ctx, b, model.GenerationBeliefVector, obs, svc.ActiveBeliefGeneration, svc.BuildBeliefIndex)
		if err != nil {
			return StoreIndexIdentity{}, err
		}
		p := genPin(g)
		id.Belief, id.MemoryWM = &p, g.MemoryWatermark
	}
	return id, nil
}

type (
	activeFn func(context.Context, model.Auth, string, model.GenerationKind) (model.GenerationManifest, error)
	buildFn  func(context.Context, model.Auth, model.BuildRequest) (model.GenerationManifest, error)
)

// ensure reuses a ready generation that matches the source watermarks, else builds one on top
// of the active one.
func ensure(ctx context.Context, b StoreBinding, kind model.GenerationKind, obs observation, active activeFn, build buildFn) (model.GenerationManifest, error) {
	cur, err := active(ctx, b.Auth, b.SpaceID, kind)
	if err == nil && cur.ID != "" && cur.State == model.GenerationReady && cur.EmbeddingProfileID == b.Embedding.ID && cur.CorpusWatermark == obs.corpus && cur.ControlWatermark == obs.control && (!beliefKind(kind) || cur.MemoryWatermark == obs.memory) {
		return cur, nil
	}
	g, err := build(ctx, b.Auth, model.BuildRequest{SpaceID: b.SpaceID, Kind: kind, ExpectedActive: cur.ID})
	if err != nil || g.State != model.GenerationReady || g.EmbeddingProfileID != b.Embedding.ID {
		return model.GenerationManifest{}, ident.Fail(ident.CodeRetrievalFailed, "index build "+string(kind))
	}
	return g, nil
}

// Verify re-reads scope, source identity, watermarks and active generations; any difference
// from want is ident.CodeIdentityDrift (or CodeScopeMismatch for a foreign scope).
func Verify(ctx context.Context, svc Service, b StoreBinding, want StoreIndexIdentity) error {
	if b.Scope.ScopeSHA != want.ScopeSHA || b.Scope.Split != want.Split {
		return ident.Fail(ident.CodeScopeMismatch, "scope")
	}
	if err := checkPins(b, want.Cell); err != nil {
		return err
	}
	obs, err := observe(ctx, svc, b)
	if err != nil {
		return err
	}
	drift := func(what string) error { return ident.Fail(ident.CodeIdentityDrift, what) }
	if obs.logical != want.LogicalSourceSHA || obs.corpus != want.CorpusWM || obs.control != want.ControlWM {
		return drift("source")
	}
	if runtimeSHA(b) != want.RuntimeSHA || b.SnapshotSHA != want.SnapshotSHA {
		return drift("runtime pins")
	}
	e := b.Extraction
	if e.ConfigID != want.ExtractionConfigID || e.JobID != want.ExtractionJobID || e.ReportSHA != want.ExtractionReportSHA || e.Holes != want.Holes || e.PlanUnknown != want.PlanUnknown {
		return drift("extraction")
	}
	if needsEvidence(want.Cell) {
		g, err := svc.ActiveEvidenceGeneration(ctx, b.Auth, b.SpaceID, model.GenerationVector)
		if err != nil || genPin(g) != want.Evidence || g.EmbeddingProfileID != b.Embedding.ID {
			return drift("evidence generation")
		}
	}
	if needsBeliefs(want.Cell) {
		g, err := svc.ActiveBeliefGeneration(ctx, b.Auth, b.SpaceID, model.GenerationBeliefVector)
		if err != nil || want.Belief == nil || genPin(g) != *want.Belief || g.EmbeddingProfileID != b.Embedding.ID || g.MemoryWatermark != want.MemoryWM || obs.memory != want.MemoryWM {
			return drift("belief generation")
		}
	}
	return nil
}

// SameCorpus requires equal logical source and scope identities (raw vs Terra vs Luna).
func SameCorpus(ids ...StoreIndexIdentity) error {
	if len(ids) == 0 || !ids[0].LogicalSourceSHA.Valid() {
		return ident.Fail(ident.CodeScopeMismatch, "corpus")
	}
	for _, id := range ids[1:] {
		if id.LogicalSourceSHA != ids[0].LogicalSourceSHA || id.ScopeSHA != ids[0].ScopeSHA || id.Split != ids[0].Split {
			return ident.Fail(ident.CodeScopeMismatch, "corpus")
		}
	}
	return nil
}
