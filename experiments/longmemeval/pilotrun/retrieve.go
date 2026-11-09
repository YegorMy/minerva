package pilotrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"aluna/minerva/embed"
	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/internal/retrieval"
	"aluna/minerva/model"
	"aluna/minerva/rerank"
	"aluna/minerva/runner"
)

// EventLoc locates a Minerva event inside a case: its session and turn ordinals.
type EventLoc struct{ SessionOrdinal, TurnOrdinal int }

// CaseInputs are the model-visible inputs of one case plus the event locator.
type CaseInputs struct {
	Question longmemeval.QuestionRow
	Binding  longmemeval.CaseBinding
	Sources  longmemeval.SourceNamespace
	Events   map[string]EventLoc
}

// Tuples resolves the source tuples (time, ordinals, role) of a unit's refs.
func (c CaseInputs) Tuples(refs []model.SpanRef) ([]pilot.SourceTuple, error) {
	seen := map[[2]int]bool{}
	var out []pilot.SourceTuple
	for _, r := range refs {
		loc, ok := c.Events[r.EventID]
		if !ok {
			return nil, fmt.Errorf("case %s: unit cites an event without a locator", c.Question.CaseID)
		}
		k := [2]int{loc.SessionOrdinal, loc.TurnOrdinal}
		if seen[k] {
			continue
		}
		seen[k] = true
		var sess *longmemeval.SourceSession
		for i := range c.Sources.Sessions {
			if c.Sources.Sessions[i].Ordinal == loc.SessionOrdinal {
				sess = &c.Sources.Sessions[i]
			}
		}
		if sess == nil {
			return nil, fmt.Errorf("case %s: session ordinal %d not in sources", c.Question.CaseID, loc.SessionOrdinal)
		}
		role := ""
		for _, t := range sess.Turns {
			if t.Ordinal == loc.TurnOrdinal {
				role = t.Role
			}
		}
		if role == "" {
			return nil, fmt.Errorf("case %s: turn %d/%d not in sources", c.Question.CaseID, loc.SessionOrdinal, loc.TurnOrdinal)
		}
		out = append(out, pilot.SourceTuple{SessionTime: sess.Time.Normal, SessionOrdinal: loc.SessionOrdinal, TurnOrdinal: loc.TurnOrdinal, Role: role})
	}
	return pilot.SortSources(out), nil
}

// ToUnits converts E1 harness units (raw chunks or admitted records) into header-carrying units.
func (c CaseInputs) ToUnits(hu []harness.Unit) ([]Unit, error) {
	out := make([]Unit, len(hu))
	for i, u := range hu {
		t, err := c.Tuples(u.Sources)
		if err != nil {
			return nil, err
		}
		out[i] = Unit{ID: u.ID, Text: u.Text, Refs: u.Sources, Sources: t, Meta: u.Derived}
	}
	return out, nil
}

// UnitSource yields the candidate harness units of one cell row (raw chunks or admitted records).
type UnitSource interface {
	Units(ctx context.Context, key pilot.CellKey) ([]harness.Unit, error)
}

// RankResult is the reranked dense top-k: ids and rerank scores, aligned.
type RankResult struct {
	IDs    []string
	Scores []float64
}

// Ranker runs dense top-50 and one rerank over the units' text (the E1 retrieval, unchanged).
type Ranker interface {
	Rank(ctx context.Context, question string, units []harness.Unit) (RankResult, error)
}

// LocalRanker uses the pinned local embedding and reranker endpoints through harness.Retrieve.
type LocalRanker struct {
	Embedder  embed.Embedder
	Reranker  rerank.Reranker
	Embedding model.EmbeddingProfile
	Search    model.SearchProfile
}

// Rank builds the dense index of the scoped units and retrieves.
func (l LocalRanker) Rank(ctx context.Context, question string, units []harness.Unit) (RankResult, error) {
	idx, err := harness.BuildDense(ctx, units, l.Embedder, l.Embedding)
	if err != nil {
		return RankResult{}, err
	}
	rr, err := harness.Retrieve(ctx, idx, question, l.Embedder, l.Reranker, l.Search)
	if err != nil {
		return RankResult{}, err
	}
	return RankResult{IDs: rr.DenseIDs, Scores: rr.RerankScores}, nil
}

// RetrievalPins identify everything besides the units that shapes a retrieval record.
type RetrievalPins struct {
	RankerPin string // embedding+reranker+search profile hash
	Budget    int
}

// liveUnits reads the candidate units of a row from the pinned export (and extraction run) and
// returns them with the identity a retrieval record of this row must carry. The identity covers
// the key, every unit's id and exact rendering (text, source tuples, metadata, citation refs),
// the question, the unit rendering spec and the ranker/budget pins.
func liveUnits(ctx context.Context, ci CaseInputs, key pilot.CellKey, src UnitSource, pins RetrievalPins) (hu []harness.Unit, units []Unit, ident string, err error) {
	if hu, err = src.Units(ctx, key); err != nil {
		return nil, nil, "", err
	}
	if units, err = ci.ToUnits(hu); err != nil {
		return nil, nil, "", err
	}
	parts := make([]string, len(units))
	for i, u := range units {
		r, err := RenderUnit(u)
		if err != nil {
			return nil, nil, "", err
		}
		parts[i] = u.ID + ":" + sha(r)
	}
	sort.Strings(parts)
	set, err := artifact.HashArray("lme-unitset/2", parts)
	if err != nil {
		return nil, nil, "", err
	}
	qsha := sha([]byte(ci.Question.Question))
	ident, err = artifact.HashArray("lme-retrieval/2", key.String(), set, qsha, UnitRenderSHA(), pins.RankerPin, pins.Budget)
	return hu, units, ident, err
}

// RetrieveCell computes the packed memory of one cell row.
func RetrieveCell(ctx context.Context, ci CaseInputs, key pilot.CellKey, src UnitSource, rk Ranker, pins RetrievalPins) (RetrievalRecord, error) {
	start := time.Now()
	hu, units, ident, err := liveUnits(ctx, ci, key, src, pins)
	if err != nil {
		return RetrievalRecord{}, err
	}
	var cands []Unit
	var scores []float64
	if len(units) > 0 {
		res, err := rk.Rank(ctx, ci.Question.Question, hu)
		if err != nil {
			return RetrievalRecord{}, err
		}
		if len(res.IDs) != len(res.Scores) || len(res.IDs) > harness.MaxCandidates {
			return RetrievalRecord{}, errors.New("retrieval: bad ranker output")
		}
		byID := map[string]Unit{}
		for _, u := range units {
			byID[u.ID] = u
		}
		for i, id := range res.IDs {
			u, ok := byID[id]
			if !ok {
				return RetrievalRecord{}, errors.New("retrieval: ranker returned an unknown unit")
			}
			cands, scores = append(cands, u), append(scores, res.Scores[i])
		}
	}
	pk, err := SelectAndPack(cands, scores, pins.Budget)
	if err != nil {
		return RetrievalRecord{}, err
	}
	rec := RetrievalRecord{Key: key, Identity: ident, UnitRenderSHA: UnitRenderSHA(), Candidates: len(units), Payload: string(pk.Payload),
		PayloadSHA256: pk.SHA256, PayloadBytes: len(pk.Payload), PackedUnits: len(pk.Included), OversizedIDs: pk.OversizedIDs,
		DroppedIDs: pk.BudgetDroppedIDs, ElapsedMS: time.Since(start).Milliseconds()}
	seenT := map[pilot.SourceTuple]bool{}
	for _, u := range pk.Included {
		rec.Refs = append(rec.Refs, u.Refs...)
		for _, t := range u.Sources {
			if !seenT[t] {
				seenT[t] = true
				rec.Tuples = append(rec.Tuples, t)
			}
		}
	}
	if rec.Payload == "" { // SelectAndPack of no candidates
		rec.Payload = `{"memory":[]}`
		rec.PayloadSHA256, rec.PayloadBytes = sha([]byte(rec.Payload)), len(rec.Payload)
	}
	return rec, nil
}

// RetrievalStore keeps one durable record per row key; an existing record with another identity
// is refused (never overwritten), an identical one is reused on resume.
type RetrievalStore struct{ Dir string }

func (s RetrievalStore) path(k pilot.CellKey) string {
	h, _ := artifact.HashArray("lme-retrieval-file/1", k.String())
	return filepath.Join(s.Dir, h[:32]+".json")
}

// Load returns the stored record, or (nil, nil) if absent.
func (s RetrievalStore) Load(k pilot.CellKey) (*RetrievalRecord, error) {
	b, err := os.ReadFile(s.path(k))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r RetrievalRecord
	if err := json.Unmarshal(b, &r); err != nil || r.Key != k {
		return nil, fmt.Errorf("retrieval store: record of %s is damaged", k)
	}
	if err := r.validate(); err != nil {
		return nil, fmt.Errorf("retrieval store: record of %s is inconsistent: %w", k, err)
	}
	return &r, nil
}

// memoryUnits splits a packed payload into its raw unit objects and their citation refs.
func memoryUnits(payload string) ([]json.RawMessage, []model.SpanRef, error) {
	var env struct {
		Memory []json.RawMessage `json:"memory"`
	}
	d := json.NewDecoder(strings.NewReader(payload))
	d.DisallowUnknownFields()
	if err := d.Decode(&env); err != nil || env.Memory == nil {
		return nil, nil, errors.New("payload is not a memory container")
	}
	var refs []model.SpanRef
	for _, raw := range env.Memory {
		var u struct {
			Sources []refOut `json:"sources"`
		}
		if err := json.Unmarshal(raw, &u); err != nil || len(u.Sources) == 0 {
			return nil, nil, errors.New("payload unit has no citation refs")
		}
		for _, r := range u.Sources {
			refs = append(refs, model.SpanRef{EventID: r.EventID, Revision: r.Revision, PartIndex: r.PartIndex, Start: r.Start, End: r.End})
		}
	}
	return env.Memory, refs, nil
}

// validate checks the record against itself: payload hash and length, unit count, and that the
// stored citation allowlist is exactly the refs of the units inside the stored payload.
func (r RetrievalRecord) validate() error {
	if r.Identity == "" || r.UnitRenderSHA != UnitRenderSHA() {
		return errors.New("identity or unit rendering pin missing or changed")
	}
	if sha([]byte(r.Payload)) != r.PayloadSHA256 || len(r.Payload) != r.PayloadBytes {
		return errors.New("payload differs from its recorded hash or length")
	}
	units, refs, err := memoryUnits(r.Payload)
	if err != nil {
		return err
	}
	if len(units) != r.PackedUnits || len(refs) != len(r.Refs) {
		return errors.New("payload unit or ref count differs from the record")
	}
	for i := range refs {
		if refKey(refs[i]) != refKey(r.Refs[i]) {
			return errors.New("citation allowlist differs from the refs of the payload")
		}
	}
	return nil
}

// verifyLive proves a stored record is what a fresh retrieval over the live pinned inputs would
// be built from: same identity, and every packed unit is exactly a live unit rendering.
func (r RetrievalRecord) verifyLive(units []Unit, ident string) error {
	if r.Identity != ident {
		return errors.New("retrieval identity differs from the live inputs (question, units, rendering or pins changed)")
	}
	live := map[string]bool{}
	for _, u := range units {
		b, err := RenderUnit(u)
		if err != nil {
			return err
		}
		live[string(b)] = true
	}
	packed, _, err := memoryUnits(r.Payload)
	if err != nil {
		return err
	}
	for _, p := range packed {
		if !live[string(p)] {
			return errors.New("a packed unit is not a live unit of the pinned export")
		}
	}
	return nil
}

// Save writes atomically (temp file, fsync, rename).
func (s RetrievalStore) Save(r RetrievalRecord) error {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return artifact.WriteFileSync(s.path(r.Key), b)
}

// ExportUnits implements UnitSource over the case's e1-export and the framed extraction runs.
type ExportUnits struct {
	ExportDir  string
	ContextIDs []string
	Runs       map[pilot.Cell]ArmRun
	// ExpectManifestSHA is the export manifest hash the case binding pins ("" skips the check).
	ExpectManifestSHA string
	mu                sync.Mutex // guards snap and arms: the two extractor lanes share one cached source
	snap              *harness.Snapshot
	arms              map[pilot.Cell]*harness.ArmCorpus
}

// ArmRun locates one framed extraction run of a case.
type ArmRun struct {
	RunDir, FreezePath string
	Arm                string
	Profile            runner.Profile
}

// Units returns raw canonical chunks (projection v2, as E1 arm C) or the admitted records of the
// framed extraction run, for replicate r0.
func (x *ExportUnits) Units(ctx context.Context, key pilot.CellKey) ([]harness.Unit, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	var err error
	if x.snap == nil {
		if x.snap, err = harness.OpenSnapshot(x.ExportDir); err != nil {
			return nil, err
		}
		if x.ExpectManifestSHA != "" && x.snap.ManifestSHA256() != x.ExpectManifestSHA {
			x.snap = nil
			return nil, errors.New("the export differs from the case binding in the benchmark manifest")
		}
		x.arms = map[pilot.Cell]*harness.ArmCorpus{}
	}
	if key.Representation == pilot.Raw {
		return x.snap.RawUnits(ctx, x.ContextIDs, retrieval.DefaultProjection())
	}
	cell := pilot.Cell{Representation: key.Representation, ExtractorProfile: key.ExtractorProfile}
	run, ok := x.Runs[cell]
	if !ok {
		return nil, fmt.Errorf("no extraction run for cell %s/%s", cell.Representation, cell.ExtractorProfile)
	}
	c := x.arms[cell]
	if c == nil {
		c, err = harness.ReadArm(harness.ReadArmOptions{RunDir: run.RunDir, ExportDir: x.ExportDir, FreezePath: run.FreezePath,
			Arm: run.Arm, Current: x.snap, ExpectedProfile: run.Profile, InputWrap: WrapInput})
		if err != nil {
			return nil, err
		}
		x.arms[cell] = c
	}
	return c.Select(x.ContextIDs, "r0")
}

// ---- loading the public inputs and the event locator ----

// PublicLocator derives event id -> (session ordinal, turn ordinal) from public data only: the
// sources namespace (opaque session ids, turn ordinals, contents) and the public id scheme. A turn
// with empty content has no event. No private map is involved.
func PublicLocator(src longmemeval.SourceNamespace) map[string]EventLoc {
	loc := map[string]EventLoc{}
	for _, s := range src.Sessions {
		for _, t := range s.Turns {
			if t.Content == "" {
				continue
			}
			loc[longmemeval.EventID(src.NamespaceID, s.ID, t.Ordinal)] = EventLoc{s.Ordinal, t.Ordinal}
		}
	}
	return loc
}

// LoadCaseInputs reads the model-visible side of one case from the public root and verifies it
// against the benchmark manifest: sources hash, the export manifest digest, the namespace and the
// ordered context ids. The event locator is derived from the public sources, never from the
// evaluator-private map.
func LoadCaseInputs(publicRoot string, m longmemeval.Manifest, caseID string, qs map[string]longmemeval.QuestionRow) (CaseInputs, error) {
	var ci CaseInputs
	for _, b := range m.Cases {
		if b.CaseID == caseID {
			if ci.Binding.CaseID != "" {
				return ci, fmt.Errorf("case %s appears twice in the benchmark manifest", caseID)
			}
			ci.Binding = b
		}
	}
	if ci.Binding.CaseID == "" {
		return ci, fmt.Errorf("case %s is not in the benchmark manifest", caseID)
	}
	q, ok := qs[caseID]
	if !ok {
		return ci, fmt.Errorf("case %s has no question row", caseID)
	}
	ci.Question = q
	b, err := os.ReadFile(filepath.Join(publicRoot, filepath.FromSlash(ci.Binding.SourcesPath)))
	if err != nil {
		return ci, err
	}
	if sha(b) != ci.Binding.SourcesSHA256 {
		return ci, fmt.Errorf("case %s: sources.json differs from the manifest pin", caseID)
	}
	if err := json.Unmarshal(b, &ci.Sources); err != nil {
		return ci, err
	}
	if ci.Sources.NamespaceID != ci.Binding.NamespaceID {
		return ci, fmt.Errorf("case %s: sources namespace differs from the case binding", caseID)
	}
	mb, err := os.ReadFile(filepath.Join(publicRoot, filepath.FromSlash(ci.Binding.ExportPath), artifact.ManifestName))
	if err != nil {
		return ci, err
	}
	if sha(mb) != ci.Binding.ExportManifestSHA256 {
		return ci, fmt.Errorf("case %s: the export differs from the manifest binding", caseID)
	}
	ctxs := map[int]string{}
	for _, s := range ci.Sources.Sessions {
		ctxs[s.Ordinal] = longmemeval.ContextID(ci.Sources.NamespaceID, s.ID)
	}
	if len(ci.Binding.Contexts) != len(ci.Sources.Sessions) || len(q.ContextIDs) != len(ci.Binding.Contexts) {
		return ci, fmt.Errorf("case %s: context list differs between the question, binding and sources", caseID)
	}
	for i, c := range ci.Binding.Contexts {
		if ctxs[c.SessionOrdinal] != c.ContextID || q.ContextIDs[i] != c.ContextID {
			return ci, fmt.Errorf("case %s: context %d does not match the public id scheme", caseID, i)
		}
	}
	if ci.Events = PublicLocator(ci.Sources); len(ci.Events) == 0 {
		return ci, fmt.Errorf("case %s: no events in the sources", caseID)
	}
	return ci, nil
}

// ParseQuestions decodes questions.jsonl bytes; a duplicate case id or a bad row is an error.
func ParseQuestions(b []byte) (map[string]longmemeval.QuestionRow, error) {
	out := map[string]longmemeval.QuestionRow{}
	for _, ln := range bytes.Split(b, []byte{'\n'}) {
		if len(ln) == 0 {
			continue
		}
		var q longmemeval.QuestionRow
		if err := json.Unmarshal(ln, &q); err != nil || q.CaseID == "" || q.Schema != longmemeval.QuestionsSchema {
			return nil, errors.New("questions.jsonl: bad row")
		}
		if _, dup := out[q.CaseID]; dup {
			return nil, fmt.Errorf("questions.jsonl: duplicate case %s", q.CaseID)
		}
		out[q.CaseID] = q
	}
	return out, nil
}

// PrivateInfo is the evaluator-only view of a private-map row.
type PrivateInfo struct {
	Type       string
	Abstention bool
	Gold       string
	// HitTurns are the (session ordinal, turn ordinal) pairs flagged has_answer.
	HitTurns map[[2]int]bool
}

// ParsePrivate decodes private-map.jsonl bytes into the evaluator view (judge, gold, reports
// only). Nothing from it feeds a model-visible artifact or retrieval. Duplicate case ids or
// original ids are errors.
func ParsePrivate(b []byte) (map[string]PrivateInfo, error) {
	info := map[string]PrivateInfo{}
	orig := map[string]bool{}
	for _, ln := range bytes.Split(b, []byte{'\n'}) {
		if len(ln) == 0 {
			continue
		}
		var r longmemeval.PrivateRow
		if err := json.Unmarshal(ln, &r); err != nil || r.CaseID == "" {
			return nil, errors.New("private map: bad row")
		}
		if _, dup := info[r.CaseID]; dup || orig[r.OriginalID] {
			return nil, fmt.Errorf("private map: duplicate row for %s", r.CaseID)
		}
		orig[r.OriginalID] = true
		g, err := pilot.FormatGold(r.Answer)
		if err != nil {
			return nil, fmt.Errorf("private map: case gold: %w", err)
		}
		pi := PrivateInfo{Type: r.QuestionType, Abstention: r.Abstention, Gold: g, HitTurns: map[[2]int]bool{}}
		for _, s := range r.Sessions {
			for _, t := range s.Turns {
				if !t.OmittedEmpty && t.EventID != "" && t.HasAnswer {
					pi.HitTurns[[2]int{s.Ordinal, t.Ordinal}] = true
				}
			}
		}
		info[r.CaseID] = pi
	}
	return info, nil
}
