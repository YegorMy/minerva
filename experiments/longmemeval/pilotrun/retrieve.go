package pilotrun

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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

// RetrieveCell computes the packed memory of one cell row.
func RetrieveCell(ctx context.Context, ci CaseInputs, key pilot.CellKey, src UnitSource, rk Ranker, pins RetrievalPins) (RetrievalRecord, error) {
	start := time.Now()
	hu, err := src.Units(ctx, key)
	if err != nil {
		return RetrievalRecord{}, err
	}
	units, err := ci.ToUnits(hu)
	if err != nil {
		return RetrievalRecord{}, err
	}
	ids := make([]string, len(units))
	for i, u := range units {
		ids[i] = u.ID
	}
	sort.Strings(ids)
	set, _ := artifact.HashArray("lme-unitset/1", ids)
	qsha := sha([]byte(ci.Question.Question))
	ident, err := artifact.HashArray("lme-retrieval/1", key.String(), set, qsha, UnitRenderSHA(), pins.RankerPin, pins.Budget)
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
	return &r, nil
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
	snap       *harness.Snapshot
	arms       map[pilot.Cell]*harness.ArmCorpus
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
	var err error
	if x.snap == nil {
		if x.snap, err = harness.OpenSnapshot(x.ExportDir); err != nil {
			return nil, err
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

// LoadCaseInputs reads the model-visible side of one case from the public root, and the event
// locator (event id -> session/turn ordinal) from the private map by code only; the locator
// takes nothing else from it (no type, gold, abstention or has_answer).
func LoadCaseInputs(publicRoot string, m longmemeval.Manifest, caseID string, loc map[string]map[string]EventLoc, qs map[string]longmemeval.QuestionRow) (CaseInputs, error) {
	var ci CaseInputs
	for _, b := range m.Cases {
		if b.CaseID == caseID {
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
	ci.Events = loc[caseID]
	if len(ci.Events) == 0 {
		return ci, fmt.Errorf("case %s: no event locator", caseID)
	}
	return ci, nil
}

// LoadQuestions reads questions.jsonl.
func LoadQuestions(path string) (map[string]longmemeval.QuestionRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]longmemeval.QuestionRow{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var q longmemeval.QuestionRow
		if err := json.Unmarshal(sc.Bytes(), &q); err != nil || q.CaseID == "" {
			return nil, errors.New("questions.jsonl: bad row")
		}
		out[q.CaseID] = q
	}
	return out, sc.Err()
}

// PrivateInfo is the evaluator-only view of a private-map row.
type PrivateInfo struct {
	Type       string
	Abstention bool
	Gold       string
	// HitTurns are the (session ordinal, turn ordinal) pairs flagged has_answer.
	HitTurns map[[2]int]bool
}

// LoadPrivate reads private-map.jsonl once, returning the evaluator view and the event locator.
// It is called by code only; no value from it reaches a model-visible artifact except the event
// locator ordinals.
func LoadPrivate(path string) (map[string]PrivateInfo, map[string]map[string]EventLoc, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info := map[string]PrivateInfo{}
	loc := map[string]map[string]EventLoc{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var r longmemeval.PrivateRow
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil || r.CaseID == "" {
			return nil, nil, errors.New("private map: bad row")
		}
		g, err := pilot.FormatGold(r.Answer)
		if err != nil {
			return nil, nil, fmt.Errorf("private map: case gold: %w", err)
		}
		pi := PrivateInfo{Type: r.QuestionType, Abstention: r.Abstention, Gold: g, HitTurns: map[[2]int]bool{}}
		l := map[string]EventLoc{}
		for _, s := range r.Sessions {
			for _, t := range s.Turns {
				if t.OmittedEmpty || t.EventID == "" {
					continue
				}
				l[t.EventID] = EventLoc{s.Ordinal, t.Ordinal}
				if t.HasAnswer {
					pi.HitTurns[[2]int{s.Ordinal, t.Ordinal}] = true
				}
			}
		}
		info[r.CaseID], loc[r.CaseID] = pi, l
	}
	return info, loc, sc.Err()
}
