package artifact

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"unicode/utf8"
)

// Export constants.
const (
	ExportSchema   = "e1-export/1"
	ManifestName   = "export-manifest.json"
	SuiteSynth     = "e1-synth"
	SuiteReal      = "e1-real"
	maxManifest    = 64 << 20
	maxWireInput   = 16 << 20
	maxAliasesFile = 64 << 20
	maxCanonical   = 16 << 20
)

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// IsSHA256 reports whether s is a lowercase hex sha256.
func IsSHA256(s string) bool { return sha256RE.MatchString(s) }

// InputFormat identifies the wire input format.
type InputFormat struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

// ExportSegment is one extraction unit (one model call per arm and replicate).
type ExportSegment struct {
	SegmentID       string `json:"segment_id"`
	WireInputPath   string `json:"wire_input_path"`
	WireInputSHA256 string `json:"wire_input_sha256"`
	InputBytes      int64  `json:"input_bytes"`
	AliasesPath     string `json:"aliases_path"`
	AliasesSHA256   string `json:"aliases_sha256"`
}

// ExportContext groups segments of one context; family_id links contexts for repeats.
type ExportContext struct {
	ContextID string          `json:"context_id"`
	FamilyID  string          `json:"family_id"`
	Segments  []ExportSegment `json:"segments"`
}

// ExportManifest is export-manifest.json.
type ExportManifest struct {
	Schema               string          `json:"schema"`
	Suite                string          `json:"suite"`
	SnapshotID           string          `json:"snapshot_id"`
	SourceSnapshotSHA256 string          `json:"source_snapshot_sha256"`
	InputFormat          InputFormat     `json:"input_format"`
	Contexts             []ExportContext `json:"contexts"`
}

// Alias maps the event_id used on the wire (what the model cites) to a slice of a part.
// SliceStart/SliceEnd are byte offsets into canonical/<canonical_text_sha256>.txt, which
// holds the bytes of the whole source part.
type Alias struct {
	Alias               string `json:"alias"`
	EventID             string `json:"event_id"`
	Revision            int64  `json:"revision"`
	PartIndex           int    `json:"part_index"`
	SliceStart          int    `json:"slice_start"`
	SliceEnd            int    `json:"slice_end"`
	CanonicalTextSHA256 string `json:"canonical_text_sha256"`
}

func (a Alias) validate() error {
	switch {
	case a.Alias == "" || a.EventID == "" || a.Revision <= 0:
		return formatErr("alias, event_id and revision are required")
	case a.PartIndex < 0 || a.SliceStart < 0 || a.SliceEnd < a.SliceStart:
		return formatErr("bad part or slice")
	case !IsSHA256(a.CanonicalTextSHA256):
		return formatErr("bad canonical_text_sha256")
	}
	return nil
}

// Validate checks the manifest shape (not the files).
func (m ExportManifest) Validate() error {
	switch {
	case m.Schema != ExportSchema:
		return formatErr("schema must be %s", ExportSchema)
	case m.Suite != SuiteSynth && m.Suite != SuiteReal:
		return formatErr("suite must be %s or %s", SuiteSynth, SuiteReal)
	case m.SnapshotID == "":
		return formatErr("snapshot_id is required")
	case !IsSHA256(m.SourceSnapshotSHA256) || !IsSHA256(m.InputFormat.SHA256) || m.InputFormat.ID == "":
		return formatErr("bad source_snapshot_sha256 or input_format")
	case len(m.Contexts) == 0:
		return formatErr("no contexts")
	}
	ctxs, segs := map[string]bool{}, map[string]bool{}
	for _, c := range m.Contexts {
		if c.ContextID == "" || c.FamilyID == "" || ctxs[c.ContextID] || len(c.Segments) == 0 {
			return formatErr("bad or duplicate context")
		}
		ctxs[c.ContextID] = true
		for _, s := range c.Segments {
			if s.SegmentID == "" || segs[s.SegmentID] || s.InputBytes <= 0 || !IsSHA256(s.WireInputSHA256) ||
				SafeRel(s.WireInputPath) != nil || SafeRel(s.AliasesPath) != nil || !IsSHA256(s.AliasesSHA256) {
				return formatErr("bad or duplicate segment")
			}
			segs[s.SegmentID] = true
		}
	}
	return nil
}

// Export is a verified, loaded export directory.
type Export struct {
	Dir            string
	Manifest       ExportManifest
	ManifestSHA256 string
}

// ReadExport loads and verifies an export: manifest shape, every wire input (hash and size),
// every aliases file, every referenced canonical file (hash, slice bounds) and the
// source_snapshot_sha256 recomputed from the aliases. Aliases within a segment are unique.
func ReadExport(dir string) (*Export, error) {
	raw, err := ReadFileLimited(filepath.Join(dir, ManifestName), maxManifest)
	if err != nil {
		return nil, err
	}
	var m ExportManifest
	if err := DecodeStrict(raw, &m); err != nil {
		return nil, err
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	ex := &Export{Dir: dir, Manifest: m, ManifestSHA256: SHA256Hex(raw)}
	var tuples []SourceTuple
	for _, c := range m.Contexts {
		for _, s := range c.Segments {
			wire, err := ex.WireInput(s)
			if err != nil {
				return nil, err
			}
			if int64(len(wire)) != s.InputBytes {
				return nil, formatErr("segment input_bytes mismatch")
			}
			als, err := ex.Aliases(s)
			if err != nil {
				return nil, err
			}
			if err := validateSegment(wire, c.ContextID, als, ex.Canonical); err != nil {
				return nil, fmt.Errorf("segment %q: %w", s.SegmentID, err)
			}
			for _, a := range als {
				tuples = append(tuples, SourceTuple{a.EventID, a.Revision, a.PartIndex, a.CanonicalTextSHA256})
			}
		}
	}
	got, err := SourceSnapshotSHA256(tuples)
	if err != nil {
		return nil, err
	}
	if got != m.SourceSnapshotSHA256 {
		return nil, formatErr("source_snapshot_sha256 does not match the aliases")
	}
	return ex, nil
}

// Segment finds a segment and its context by segment_id.
func (e *Export) Segment(id string) (ExportContext, ExportSegment, bool) {
	for _, c := range e.Manifest.Contexts {
		for _, s := range c.Segments {
			if s.SegmentID == id {
				return c, s, true
			}
		}
	}
	return ExportContext{}, ExportSegment{}, false
}

// WireInput reads the segment's wire input bytes and verifies their hash.
func (e *Export) WireInput(s ExportSegment) ([]byte, error) {
	b, err := ReadInside(e.Dir, s.WireInputPath, maxWireInput)
	if err != nil {
		return nil, err
	}
	if SHA256Hex(b) != s.WireInputSHA256 {
		return nil, formatErr("wire input hash mismatch")
	}
	return b, nil
}

// Aliases reads the segment's alias file (JSONL of Alias).
func (e *Export) Aliases(s ExportSegment) ([]Alias, error) {
	b, err := ReadInside(e.Dir, s.AliasesPath, maxAliasesFile)
	if err != nil {
		return nil, err
	}
	if SHA256Hex(b) != s.AliasesSHA256 {
		return nil, formatErr("aliases file hash mismatch")
	}
	var out []Alias
	seen := map[string]bool{}
	err = DecodeJSONL(b, func(l []byte) error {
		var a Alias
		if err := DecodeStrict(l, &a); err != nil {
			return err
		}
		if err := a.validate(); err != nil {
			return err
		}
		if seen[a.Alias] {
			return formatErr("duplicate alias in segment")
		}
		seen[a.Alias] = true
		out = append(out, a)
		return nil
	})
	return out, err
}

// Canonical reads canonical/<sha>.txt and verifies its hash.
func (e *Export) Canonical(sha string) ([]byte, error) {
	if !IsSHA256(sha) {
		return nil, formatErr("bad canonical hash")
	}
	b, err := ReadInside(e.Dir, "canonical/"+sha+".txt", maxCanonical)
	if err != nil {
		return nil, err
	}
	if SHA256Hex(b) != sha {
		return nil, formatErr("canonical text hash mismatch")
	}
	if !utf8.Valid(b) {
		return nil, formatErr("canonical text is not valid UTF-8")
	}
	return b, nil
}

// validateSegment checks that a wire input and its aliases describe each other exactly: the
// wire decodes strictly, belongs to the context, has unique event ids, every wire event is an
// issued alias and every alias appears in the wire once, and each event's text equals the
// canonical bytes of its slice, which lie on rune boundaries of valid UTF-8.
func validateSegment(wire []byte, contextID string, als []Alias, canon func(string) ([]byte, error)) error {
	var w WireConversation
	if err := DecodeStrict(wire, &w); err != nil {
		return err
	}
	if w.ContextID != contextID || w.ConversationID == "" || len(w.Events) != len(als) {
		return formatErr("wire context or event count differs from the aliases")
	}
	byAlias := make(map[string]Alias, len(als))
	for _, a := range als {
		if err := a.validate(); err != nil {
			return err
		}
		byAlias[a.Alias] = a
	}
	seen := map[string]bool{}
	for _, ev := range w.Events {
		a, ok := byAlias[ev.EventID]
		if !ok || seen[ev.EventID] {
			return formatErr("wire event is not an issued alias or is repeated")
		}
		seen[ev.EventID] = true
		whole, err := canon(a.CanonicalTextSHA256)
		if err != nil {
			return err
		}
		if a.SliceEnd > len(whole) {
			return formatErr("alias slice outside canonical text")
		}
		if (a.SliceStart < len(whole) && !utf8.RuneStart(whole[a.SliceStart])) || (a.SliceEnd < len(whole) && !utf8.RuneStart(whole[a.SliceEnd])) {
			return formatErr("alias slice is not on rune boundaries")
		}
		if ev.Text != string(whole[a.SliceStart:a.SliceEnd]) {
			return formatErr("wire text differs from the canonical slice")
		}
	}
	return nil
}

// WireEvent is one event in the wire input (user message).
type WireEvent struct {
	EventID string  `json:"event_id"`
	Role    string  `json:"role"`
	Speaker *string `json:"speaker"`
	Time    *string `json:"time"`
	Text    string  `json:"text"`
}

// WireConversation is the user message of one extraction call, fields in this order.
type WireConversation struct {
	ConversationID string      `json:"conversation_id"`
	ContextID      string      `json:"context_id"`
	Events         []WireEvent `json:"events"`
}

// MarshalWire serialises the conversation with encoding/json, no HTML escaping, no LF.
func MarshalWire(c WireConversation) ([]byte, error) {
	if c.Events == nil {
		c.Events = []WireEvent{}
	}
	return Marshal(c)
}

// SegmentBuild is the input of WriteExport for one segment.
type SegmentBuild struct {
	SegmentID string
	WireInput []byte  // exact user-message bytes
	Aliases   []Alias // canonical_text_sha256 must be a key of Canonical
	Canonical map[string][]byte
}

// ContextBuild groups segment builds.
type ContextBuild struct {
	ContextID, FamilyID string
	Segments            []SegmentBuild
}

// ExportBuild is the input of WriteExport.
type ExportBuild struct {
	Suite, SnapshotID string
	InputFormat       InputFormat
	Contexts          []ContextBuild
}

// WriteExport writes a new export directory (dir must not exist or be empty) and returns the
// manifest. Files are named by hash of the segment id so any id is path-safe.
func WriteExport(dir string, b ExportBuild) (ExportManifest, error) {
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return ExportManifest{}, fmt.Errorf("e1 export: %s is not empty", dir)
	}
	m := ExportManifest{Schema: ExportSchema, Suite: b.Suite, SnapshotID: b.SnapshotID, InputFormat: b.InputFormat}
	var tuples []SourceTuple
	canon := map[string][]byte{}
	for _, c := range b.Contexts {
		ec := ExportContext{ContextID: c.ContextID, FamilyID: c.FamilyID}
		for _, s := range c.Segments {
			id := SHA256Hex([]byte(s.SegmentID))
			seg := ExportSegment{SegmentID: s.SegmentID, WireInputPath: "wire/" + id + ".json",
				WireInputSHA256: SHA256Hex(s.WireInput), InputBytes: int64(len(s.WireInput)), AliasesPath: "aliases/" + id + ".jsonl"}
			canonOf := func(sha string) ([]byte, error) {
				cb, ok := s.Canonical[sha]
				if !ok || SHA256Hex(cb) != sha || !utf8.Valid(cb) {
					return nil, formatErr("missing, mismatching or non-UTF-8 canonical text")
				}
				return cb, nil
			}
			als := append([]Alias(nil), s.Aliases...)
			sort.SliceStable(als, func(i, j int) bool { return als[i].Alias < als[j].Alias })
			var lines []byte
			for _, a := range als {
				if err := a.validate(); err != nil {
					return m, err
				}
				cb, ok := s.Canonical[a.CanonicalTextSHA256]
				if !ok || SHA256Hex(cb) != a.CanonicalTextSHA256 || a.SliceEnd > len(cb) {
					return m, formatErr("alias %q lacks matching canonical text", a.Alias)
				}
				canon[a.CanonicalTextSHA256] = cb
				tuples = append(tuples, SourceTuple{a.EventID, a.Revision, a.PartIndex, a.CanonicalTextSHA256})
				l, err := JSONLine(a)
				if err != nil {
					return m, err
				}
				lines = append(lines, l...)
			}
			seg.AliasesSHA256 = SHA256Hex(lines)
			if err := validateSegment(s.WireInput, c.ContextID, als, canonOf); err != nil {
				return m, fmt.Errorf("segment %q: %w", s.SegmentID, err)
			}
			if err := WriteFileSync(filepath.Join(dir, seg.WireInputPath), s.WireInput); err != nil {
				return m, err
			}
			if err := WriteFileSync(filepath.Join(dir, seg.AliasesPath), lines); err != nil {
				return m, err
			}
			ec.Segments = append(ec.Segments, seg)
		}
		m.Contexts = append(m.Contexts, ec)
	}
	for sha, cb := range canon {
		if err := WriteFileSync(filepath.Join(dir, "canonical", sha+".txt"), cb); err != nil {
			return m, err
		}
	}
	var err error
	if m.SourceSnapshotSHA256, err = SourceSnapshotSHA256(tuples); err != nil {
		return m, err
	}
	if err := m.Validate(); err != nil {
		return m, err
	}
	raw, err := Marshal(m)
	if err != nil {
		return m, err
	}
	return m, WriteFileSync(filepath.Join(dir, ManifestName), raw)
}
