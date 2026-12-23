package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/extract"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

// ErrIncomplete means the requested extraction has not published a complete result.
// It is not an empty, successful memory and must remain in the evaluation denominator.
var ErrIncomplete = errors.New("e1 harness: extraction incomplete")

// ErrContextUnavailable distinguishes a missing scope from successful empty memory.
// Both derived selection and raw C use this error for an absent current context.
var ErrContextUnavailable = errors.New("e1 harness: current context unavailable")

const (
	maxReadJournalBytes    = 64 << 20
	maxReadRecordsBytes    = 8 << 20
	maxReadProvenanceBytes = 8 << 20
)

type partKey struct {
	event string
	rev   int64
	part  int
}

type sourcePart struct {
	sha    string
	text   []byte
	ranges map[string][][2]int // visibility is independent for every context
}

// Snapshot is a verified, in-memory source view. Its parts are private so callers cannot
// replace the canonical bytes after validation. No question or gold data enters this view.
type Snapshot struct {
	id, sourceSHA, manifestSHA string
	parts                      map[partKey]*sourcePart
	contexts                   map[string]bool
	aliases                    map[string]map[string]artifact.Alias
	canonical                  map[string][]byte
	wires                      map[string][]byte
}

// OpenSnapshot verifies every artifact before retaining the selected source ranges.
func OpenSnapshot(dir string) (*Snapshot, error) {
	e, err := artifact.ReadExport(dir)
	if err != nil {
		return nil, err
	}
	return snapshot(e)
}

func snapshot(e *artifact.Export) (*Snapshot, error) {
	v := &Snapshot{id: e.Manifest.SnapshotID, sourceSHA: e.Manifest.SourceSnapshotSHA256,
		manifestSHA: e.ManifestSHA256, parts: map[partKey]*sourcePart{}, contexts: map[string]bool{},
		aliases: map[string]map[string]artifact.Alias{}, canonical: map[string][]byte{}, wires: map[string][]byte{}}
	for _, c := range e.Manifest.Contexts {
		v.contexts[c.ContextID] = true
		for _, s := range c.Segments {
			wire, err := e.WireInput(s)
			if err != nil {
				return nil, err
			}
			v.wires[s.SegmentID] = wire
			as, err := e.Aliases(s)
			if err != nil {
				return nil, err
			}
			v.aliases[s.SegmentID] = map[string]artifact.Alias{}
			for _, a := range as {
				v.aliases[s.SegmentID][a.Alias] = a
				k := partKey{a.EventID, a.Revision, a.PartIndex}
				p := v.parts[k]
				if p == nil {
					b, ok := v.canonical[a.CanonicalTextSHA256]
					if !ok {
						b, err = e.Canonical(a.CanonicalTextSHA256)
						if err != nil {
							return nil, err
						}
						v.canonical[a.CanonicalTextSHA256] = b
					}
					p = &sourcePart{sha: a.CanonicalTextSHA256, text: b, ranges: map[string][][2]int{}}
					v.parts[k] = p
				} else if p.sha != a.CanonicalTextSHA256 {
					return nil, invalid()
				}
				p.ranges[c.ContextID] = append(p.ranges[c.ContextID], [2]int{a.SliceStart, a.SliceEnd})
			}
		}
	}
	for _, p := range v.parts {
		for id, ranges := range p.ranges {
			p.ranges[id] = mergeRanges(ranges)
		}
	}
	return v, nil
}

func mergeRanges(ranges [][2]int) [][2]int {
	sort.Slice(ranges, func(i, j int) bool { return ranges[i][0] < ranges[j][0] })
	merged := make([][2]int, 0, len(ranges))
	for _, r := range ranges {
		if n := len(merged); n > 0 && r[0] <= merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], r[1])
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}

func (s *Snapshot) ID() string             { return s.id }
func (s *Snapshot) SourceSHA256() string   { return s.sourceSHA }
func (s *Snapshot) ManifestSHA256() string { return s.manifestSHA }

func (s *Snapshot) span(ref model.SpanRef, contextID string) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	p := s.parts[partKey{ref.EventID, ref.Revision, ref.PartIndex}]
	if p == nil {
		return nil, false
	}
	return resolveSpan(p, ref, p.ranges[contextID])
}

// spanInScope admits a raw canonical chunk covered by the union of the explicitly
// selected contexts; derived-record admission still uses its original single context.
func (s *Snapshot) spanInScope(ref model.SpanRef, contexts map[string]bool) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	p := s.parts[partKey{ref.EventID, ref.Revision, ref.PartIndex}]
	if p == nil {
		return nil, false
	}
	var ranges [][2]int
	for id := range contexts {
		ranges = append(ranges, p.ranges[id]...)
	}
	return resolveSpan(p, ref, mergeRanges(ranges))
}

func resolveSpan(p *sourcePart, ref model.SpanRef, ranges [][2]int) ([]byte, bool) {
	if ref.ValidateShape() != nil {
		return nil, false
	}
	if p == nil || ref.End > len(p.text) ||
		(ref.PartSHA256 != "" && ref.PartSHA256 != p.sha) || !utf8.RuneStart(p.text[ref.Start]) ||
		(ref.End < len(p.text) && !utf8.RuneStart(p.text[ref.End])) {
		return nil, false
	}
	for _, r := range ranges {
		if ref.Start >= r[0] && ref.End <= r[1] {
			return p.text[ref.Start:ref.End], true
		}
	}
	return nil, false
}

func contextSet(ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, invalid()
	}
	set := map[string]bool{}
	for _, id := range ids {
		if id == "" || set[id] {
			return nil, invalid()
		}
		set[id] = true
	}
	return set, nil
}

// RawUnits uses Minerva's canonical chunker unchanged, retaining original bytes and refs.
// A partially exported part is refused rather than exposing bytes outside visible slices
// or weakening C by silently dropping fragments. Empty text produces no chunk.
func (s *Snapshot) RawUnits(ctx context.Context, contextIDs []string, profile model.ProjectionProfile) ([]Unit, error) {
	set, err := contextSet(contextIDs)
	if err != nil || s == nil {
		return nil, invalid()
	}
	for id := range set {
		if !s.contexts[id] {
			return nil, ErrContextUnavailable
		}
	}
	p, err := retrieval.NewProjector(profile)
	if err != nil {
		return nil, err
	}
	var out []Unit
	for k, part := range s.parts {
		var ranges [][2]int
		for id := range set {
			ranges = append(ranges, part.ranges[id]...)
		}
		if len(ranges) == 0 {
			continue
		}
		ranges = mergeRanges(ranges)
		if len(ranges) != 1 || ranges[0] != [2]int{0, len(part.text)} {
			return nil, invalid()
		}
		// Project one original part at a time, then restore its canonical part index.
		chunks, err := p.Chunks(ctx, model.SourcePart{
			Ref:   model.EventRef{EventID: k.event, Revision: k.rev, Parts: 1},
			Parts: []model.Part{{Kind: "text", Text: string(part.text)}},
		})
		if err != nil {
			return nil, err
		}
		for _, chunk := range chunks {
			d := chunk.Document
			d.SourceSpans[0].PartIndex = k.part
			d.ID = model.IndexDocumentID(d)
			out = append(out, Unit{ID: d.ID, Text: chunk.Source, Sources: d.SourceSpans})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type ReadArmOptions struct {
	RunDir, ExportDir, FreezePath string
	Arm                           string
	Current                       *Snapshot
	// Required: full execution profile pinned by the caller's experiment manifest.
	// No backend is constructed and no credentials or client processes are consulted.
	ExpectedProfile runner.Profile
	// InputWrap, when set, must be the same pure function the extraction run was started with
	// (extract.Options.InputWrap): request identities are recomputed from the wrapped wire input.
	// Nil keeps the frozen E1 identity check unchanged.
	InputWrap func(wire []byte) []byte
}

// ReadTask preserves failed/unrun tasks separately from accepted empty output. Units are
// admitted only after bundle verification and current-source checks. Removed records are
// counted as whole units, including when only one of their sources became unavailable.
type ReadTask struct {
	TaskID, ContextID, SegmentID, ReplicateID string
	Status                                    string
	Units                                     []Unit
	DroppedUnavailableIDs                     []string
}

type ArmCorpus struct {
	Arm, RunID, FreezeSHA256, SourceSHA256, CurrentSHA256 string
	Tasks                                                 []ReadTask
	currentContexts                                       map[string]bool
}

// Select requires every selected context/segment to have an accepted result for the exact
// replicate. It never fills a missing repeat from r0 or returns partial memory as success.
func (c ArmCorpus) Select(contextIDs []string, replicateID string) ([]Unit, error) {
	set, err := contextSet(contextIDs)
	if err != nil || replicateID == "" {
		return nil, invalid()
	}
	for id := range set {
		if !c.currentContexts[id] {
			return nil, ErrContextUnavailable
		}
	}
	segments := map[string]bool{}
	found := map[string]bool{}
	contextsFound := map[string]bool{}
	var out []Unit
	for _, t := range c.Tasks {
		if !set[t.ContextID] {
			continue
		}
		segments[t.SegmentID] = true
		if t.ReplicateID == replicateID {
			if t.Status != string(runner.StatusOK) {
				return nil, ErrIncomplete
			}
			found[t.SegmentID] = true
			contextsFound[t.ContextID] = true
			for _, unit := range t.Units {
				out = append(out, cloneUnit(unit))
			}
		}
	}
	for id := range set {
		if !contextsFound[id] {
			return nil, ErrIncomplete
		}
	}
	for id := range segments {
		if !found[id] {
			return nil, ErrIncomplete
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func cloneUnit(u Unit) Unit {
	u.Sources = append([]model.SpanRef(nil), u.Sources...)
	if u.Derived != nil {
		m := *u.Derived
		m.Flags = append([]string(nil), m.Flags...)
		if m.ValidFrom != nil {
			value := *m.ValidFrom
			m.ValidFrom = &value
		}
		if m.ValidTo != nil {
			value := *m.ValidTo
			m.ValidTo = &value
		}
		u.Derived = &m
	}
	return u
}

// checkProfile binds the independently pinned execution profile to the settings. Adapter
// version is supplied by that execution pin, rather than guessed from current binaries.
func checkProfile(fz *extract.LoadedFreeze, p runner.Profile) error {
	s, err := runnerconfig.Parse(fz.Settings)
	if err != nil {
		return err
	}
	mode, base, tokenParam := s.SchemaMode, strings.TrimRight(s.BaseURL, "/"), s.TokenLimitParam
	if tokenParam == "max_tokens" {
		tokenParam = ""
	}
	if s.Provider != runnerconfig.ProviderOpenAICompatible {
		base = "cli:" + strings.TrimSuffix(s.Provider, "-cli")
		if mode == "" {
			mode = runner.SchemaModeNative
		}
	}
	if p.Kind != s.Provider || p.BaseURL != base || p.Model != s.Model || p.Model != fz.Model() ||
		p.ModelRevision != s.ModelRevision || p.JSONSchemaMode != mode || p.MaxOutputTokens != s.MaxOutputTokens ||
		p.TokenLimitParam != tokenParam || p.ReasoningEffort != s.ReasoningEffort ||
		!reflect.DeepEqual(p.Temperature, s.Temperature) || p.AdapterVersion == "" {
		return invalid()
	}
	return nil
}

func requestIdentity(fz *extract.LoadedFreeze, p runner.Profile, arm string, wire []byte) (string, string, error) {
	maxOut := fz.Limits.MaxOutputTokens
	if strings.HasSuffix(p.Kind, "-cli") {
		maxOut = 0
	}
	req := runner.Request{TaskID: "identity", AttemptID: "identity", Instructions: fz.Instructions(arm),
		Input: string(wire), Schema: fz.Schema, Labels: map[string]string{"stage": fz.Stage, "arm": arm},
		Limits: runner.Limits{MaxInputBytes: max(runner.DefaultMaxInputBytes, len(wire)+1), MaxOutputBytes: 32 << 10, MaxOutputTokens: maxOut}}
	fp, err := runner.Fingerprint(req, p)
	if err != nil {
		return "", "", err
	}
	sha, err := artifact.HashArray("e1-request/1", artifact.SHA256Hex([]byte(req.Instructions)), artifact.SHA256Hex(wire),
		artifact.SHA256Hex(fz.Schema), req.Limits.MaxInputBytes, req.Limits.MaxOutputBytes, req.Limits.MaxOutputTokens, fz.Limits.TimeoutMS)
	return sha, fp, err
}

// ReadArm is read-only: it never repairs a journal, retries extraction, or opens a model.
// It binds the full run schedule to the freeze and source export, replays terminal results,
// and rechecks admission against the original canonical bytes before applying visibility.
func ReadArm(o ReadArmOptions) (*ArmCorpus, error) {
	if (o.Arm != "A" && o.Arm != "B") || o.Current == nil {
		return nil, invalid()
	}
	fz, err := extract.LoadFreeze(o.FreezePath)
	if err != nil {
		return nil, err
	}
	if err := checkProfile(fz, o.ExpectedProfile); err != nil {
		return nil, err
	}
	ex, err := artifact.ReadExport(o.ExportDir)
	if err != nil {
		return nil, err
	}
	if ex.Manifest.InputFormat.SHA256 != fz.InputFormat.SHA256 {
		return nil, invalid()
	}
	original, err := snapshot(ex)
	if err != nil {
		return nil, err
	}
	run, err := artifact.ReadRun(o.RunDir)
	if err != nil {
		return nil, err
	}
	want := artifact.RunFile{FinancialProtocol: fz.FinancialProtocol, Schema: artifact.RunSchema, RunID: run.RunID, FreezeSHA256: fz.SHA256, ExportManifestSHA256: ex.ManifestSHA256}
	reps := map[string][]string{}
	for _, r := range fz.Replication {
		if _, _, ok := ex.Segment(r.SegmentID); !ok {
			return nil, invalid()
		}
		reps[r.SegmentID] = r.ReplicateIDs
	}
	out := &ArmCorpus{Arm: o.Arm, RunID: run.RunID, FreezeSHA256: fz.SHA256, SourceSHA256: original.sourceSHA, CurrentSHA256: o.Current.sourceSHA,
		currentContexts: map[string]bool{}}
	for id := range o.Current.contexts {
		out.currentContexts[id] = true
	}
	indices := map[string]int{}
	identities := map[string][2]string{}
	for _, c := range ex.Manifest.Contexts {
		for _, s := range c.Segments {
			reqSHA, fp, err := requestIdentity(fz, o.ExpectedProfile, o.Arm, wireFor(o, original.wires[s.SegmentID]))
			if err != nil {
				return nil, err
			}
			identities[s.SegmentID] = [2]string{reqSHA, fp}
			rs := reps[s.SegmentID]
			if len(rs) == 0 {
				rs = []string{"r0"}
			}
			want.Schedule = append(want.Schedule, artifact.ScheduleEntry{SegmentID: s.SegmentID, Arm: o.Arm, ReplicateIDs: rs})
			for _, rep := range rs {
				id, err := artifact.TaskID(artifact.TaskIDParts{RunID: run.RunID, FreezeSHA256: fz.SHA256,
					SnapshotID: ex.Manifest.SnapshotID, SourceSnapshotSHA256: ex.Manifest.SourceSnapshotSHA256,
					Arm: o.Arm, SegmentID: s.SegmentID, ReplicateID: rep, WireInputSHA256: s.WireInputSHA256,
					PromptSHA256: artifact.SHA256Hex([]byte(fz.Instructions(o.Arm))), SchemaSHA256: artifact.SHA256Hex(fz.Schema),
					InputFormatSHA256: ex.Manifest.InputFormat.SHA256})
				if err != nil {
					return nil, err
				}
				indices[id] = len(out.Tasks)
				out.Tasks = append(out.Tasks, ReadTask{TaskID: id, ContextID: c.ContextID, SegmentID: s.SegmentID, ReplicateID: rep, Status: "unrun"})
			}
		}
	}
	if err := run.Matches(want); err != nil {
		return nil, err
	}
	st, err := artifact.ReadJournalWithLimit(o.RunDir, maxReadJournalBytes)
	if err != nil {
		return nil, err
	}
	if st.Torn != nil || len(st.Dangling()) > 0 {
		return nil, ErrIncomplete
	}
	schema, err := runner.CompileSchema(fz.Schema)
	if err != nil {
		return nil, err
	}
	for id, state := range st.Tasks {
		i, ok := indices[id]
		if !ok {
			return nil, invalid()
		}
		t := &out.Tasks[i]
		identity := identities[t.SegmentID]
		for _, a := range state.Started {
			finished := state.Finished[a.AttemptID]
			if a.Arm != o.Arm || a.SegmentID != t.SegmentID || a.ReplicateID != t.ReplicateID ||
				a.ConfigSHA256 != fz.RunnerSettings.SHA256 || a.BackendProfileID != fz.BackendProfileID ||
				a.RequestSHA256 != identity[0] || a.Fingerprint != identity[1] ||
				finished.Provider != fz.Provider() || finished.Model != fz.Model() {
				return nil, invalid()
			}
			t.Status = string(state.Finished[a.AttemptID].Status)
		}
		if state.Accepted == "" {
			continue
		}
		bundle, err := st.LoadAcceptedWithLimits(o.RunDir, id, artifact.Limits{
			OutputBytes: 32 << 10, RecordsBytes: maxReadRecordsBytes, ProvenanceBytes: maxReadProvenanceBytes,
		})
		if err != nil {
			return nil, err
		}
		payload, code, _ := schema.Validate(bundle.Output, 32<<10)
		if code != "" {
			return nil, invalid()
		}
		ad, err := extract.Admit(payload, extract.TaskMeta{TaskID: id, AttemptID: state.Accepted, Arm: o.Arm,
			ReplicateID: t.ReplicateID, SnapshotID: ex.Manifest.SnapshotID, ContextID: t.ContextID, SegmentID: t.SegmentID},
			original.aliases[t.SegmentID], func(sha string) ([]byte, error) {
				b, ok := original.canonical[sha]
				if !ok {
					return nil, invalid()
				}
				return b, nil
			})
		if err != nil {
			return nil, err
		}
		gotR, e1 := artifact.EncodeRecords(bundle.Records)
		wantR, e2 := artifact.EncodeRecords(ad.Records)
		gotP, e3 := artifact.EncodeProvenance(bundle.Provenance)
		wantP, e4 := artifact.EncodeProvenance(ad.Provenance)
		terminal := state.Finished[state.Accepted].Result
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || !bytes.Equal(gotR, wantR) || !bytes.Equal(gotP, wantP) ||
			ad.Flagged != terminal.Flagged || len(ad.Rejected) != len(terminal.Rejected) {
			return nil, invalid()
		}
		for j := range ad.Rejected {
			if ad.Rejected[j] != terminal.Rejected[j] {
				return nil, invalid()
			}
		}
		t.Status = string(runner.StatusOK)
		for _, r := range bundle.Records {
			live := true
			for _, ref := range r.Citations {
				old, valid := original.span(ref, t.ContextID)
				now, visible := o.Current.span(ref, t.ContextID)
				if !valid {
					return nil, fmt.Errorf("e1 harness: admitted source is invalid: %w", model.ErrInvalid)
				}
				// A same-revision content change is not silently accepted, even outside the cited slice.
				key := partKey{ref.EventID, ref.Revision, ref.PartIndex}
				if !visible || !bytes.Equal(old, now) || original.parts[key].sha != o.Current.parts[key].sha {
					live = false
				}
			}
			if !live {
				t.DroppedUnavailableIDs = append(t.DroppedUnavailableIDs, r.UnitID)
				continue
			}
			t.Units = append(t.Units, Unit{ID: r.UnitID, Text: r.Text, Sources: r.Citations,
				Derived: &Metadata{Basis: r.Basis, RecordKind: r.RecordKind, Subject: r.Subject, Attribution: r.Attribution,
					Scope: r.Scope, ValidFrom: r.ValidFrom, ValidTo: r.ValidTo, Flags: r.Flags}})
		}
	}
	return out, nil
}

func wireFor(o ReadArmOptions, wire []byte) []byte {
	if o.InputWrap == nil {
		return wire
	}
	return o.InputWrap(append([]byte(nil), wire...))
}
