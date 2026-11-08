// Package segment implements segmentation/1: a pure, deterministic function that cuts the
// ordered visible parts of one context into extraction segments whose wire input (the
// frozen e1-opus-input-format/1 JSON) never exceeds a byte limit.
package segment

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"unicode/utf8"

	"aluna/minerva/experiments/e1/artifact"
)

// SpecVersion names the segmentation spec; its canonical text and hash go into the G3 manifest.
const SpecVersion = "segmentation/1"

// DefaultSegmentBytes is the default wire-byte limit of one segment.
const DefaultSegmentBytes = 16384

// Statuses of Build. A context without visible parts is never an empty successful segment.
const (
	StatusOK    = "ok"
	StatusEmpty = "empty"
)

// SpecText is the canonical text of segmentation/1. Changing a byte changes SpecSHA256.
const SpecText = `segmentation/1
input: ordered visible parts of one context; each part has event_id, revision, part_index, role, speaker, time and canonical UTF-8 text bytes.
limit: segment_bytes (default 16384) counted on the full wire JSON of the segment, as produced by encoding/json with HTML escaping off and no trailing newline: {"conversation_id":..,"context_id":..,"events":[..]}; measured, never estimated.
fill: parts are taken in order; a part joins the open segment if the wire still fits, otherwise a new segment starts. No overlap, no summaries, no reordering.
slicing: a part whose single event does not fit an empty segment is cut into non-overlapping slices on UTF-8 rune boundaries. A new segment starts at the part; every slice but the last fills its segment as far as the limit allows (largest prefix that fits, found on measured bytes); the last slice's segment stays open for the following parts.
alias: the wire event_id is "<event_id>#<revision>/<part_index>" for a whole part and "<event_id>#<revision>/<part_index>@<start>-<end>" (byte offsets into the whole part) for a slice. Aliases are unique inside a segment.
coverage: the slices of each visible part, in order, are contiguous and their union is exactly the bytes of the part.
ids: segment_id is "<context_id>/s<NN>" with NN the 1-based segment number, zero-padded to at least two digits.
errors: a slice that cannot hold one rune plus framing is an error. A context without visible parts has status empty and no segments.
`

// SpecSHA256 is the hash of SpecText.
func SpecSHA256() string {
	h := sha256.Sum256([]byte(SpecText))
	return hex.EncodeToString(h[:])
}

// ErrTooSmall is returned when one rune of a part plus the JSON framing cannot fit segment_bytes.
var ErrTooSmall = errors.New("segmentation: segment_bytes too small for one rune plus framing")

// Part is one visible source part of a context, in source order.
type Part struct {
	EventID   string
	Revision  int64
	PartIndex int
	Role      string
	Speaker   *string
	Time      *string
	Text      []byte // canonical bytes; must be non-empty valid UTF-8
}

// Event is one wire event of a segment and the source range it carries.
type Event struct {
	Alias      string
	PartPos    int // index into the input parts
	Start, End int // byte range of the part
	Sliced     bool
}

// Segment is one extraction unit.
type Segment struct {
	ID     string
	Wire   []byte
	Events []Event
}

// Result is the outcome of Build.
type Result struct {
	Status   string
	Segments []Segment
}

// Alias returns the wire event_id of a part or of a slice of it.
func Alias(eventID string, revision int64, part int, sliced bool, start, end int) string {
	a := eventID + "#" + strconv.FormatInt(revision, 10) + "/" + strconv.Itoa(part)
	if sliced {
		a += "@" + strconv.Itoa(start) + "-" + strconv.Itoa(end)
	}
	return a
}

type builder struct {
	conv, ctx string
	limit     int
	empty     int // size of the wire with no events
	cur       []artifact.WireEvent
	curMeta   []Event
	curSize   int
	segs      []Segment
	parts     []Part
}

func (b *builder) wireEvent(p Part, alias string, text []byte) artifact.WireEvent {
	return artifact.WireEvent{EventID: alias, Role: p.Role, Speaker: p.Speaker, Time: p.Time, Text: string(text)}
}

func eventLen(e artifact.WireEvent) (int, error) {
	raw, err := artifact.Marshal(e)
	return len(raw), err
}

// sizeWith returns the wire size if ev were appended to the current segment.
func (b *builder) sizeWith(ev artifact.WireEvent) (int, error) {
	n, err := eventLen(ev)
	if err != nil {
		return 0, err
	}
	s := b.curSize + n
	if len(b.cur) > 0 {
		s++ // comma
	}
	return s, nil
}

func (b *builder) add(ev artifact.WireEvent, meta Event, size int) {
	b.cur = append(b.cur, ev)
	b.curMeta = append(b.curMeta, meta)
	b.curSize = size
}

func (b *builder) flush() error {
	if len(b.cur) == 0 {
		return nil
	}
	wire, err := artifact.MarshalWire(artifact.WireConversation{ConversationID: b.conv, ContextID: b.ctx, Events: b.cur})
	if err != nil {
		return err
	}
	if len(wire) != b.curSize || len(wire) > b.limit {
		return fmt.Errorf("segmentation: internal size mismatch (%d, computed %d, limit %d)", len(wire), b.curSize, b.limit)
	}
	id := fmt.Sprintf("%s/s%02d", b.ctx, len(b.segs)+1)
	b.segs = append(b.segs, Segment{ID: id, Wire: wire, Events: b.curMeta})
	b.cur, b.curMeta, b.curSize = nil, nil, b.empty
	return nil
}

// Build cuts parts into segments. contextID is also used as conversation_id in the wire.
func Build(contextID string, parts []Part, segmentBytes int) (Result, error) {
	if contextID == "" {
		return Result{}, errors.New("segmentation: empty context id")
	}
	if segmentBytes <= 0 {
		return Result{}, errors.New("segmentation: segment_bytes must be positive")
	}
	for i, p := range parts {
		if p.EventID == "" || p.Revision <= 0 || p.PartIndex < 0 || len(p.Text) == 0 || !utf8.Valid(p.Text) {
			return Result{}, fmt.Errorf("segmentation: part %d is not a visible UTF-8 text part", i)
		}
	}
	if len(parts) == 0 {
		return Result{Status: StatusEmpty}, nil
	}
	emptyWire, err := artifact.MarshalWire(artifact.WireConversation{ConversationID: contextID, ContextID: contextID})
	if err != nil {
		return Result{}, err
	}
	b := &builder{conv: contextID, ctx: contextID, limit: segmentBytes, empty: len(emptyWire), curSize: len(emptyWire), parts: parts}
	for pos, p := range parts {
		whole := b.wireEvent(p, Alias(p.EventID, p.Revision, p.PartIndex, false, 0, 0), p.Text)
		meta := Event{Alias: whole.EventID, PartPos: pos, Start: 0, End: len(p.Text)}
		if size, err := b.sizeWith(whole); err != nil {
			return Result{}, err
		} else if size <= b.limit {
			b.add(whole, meta, size)
			continue
		}
		if err := b.flush(); err != nil {
			return Result{}, err
		}
		if size, err := b.sizeWith(whole); err != nil {
			return Result{}, err
		} else if size <= b.limit {
			b.add(whole, meta, size)
			continue
		}
		if err := b.slice(pos, p); err != nil {
			return Result{}, err
		}
	}
	if err := b.flush(); err != nil {
		return Result{}, err
	}
	res := Result{Status: StatusOK, Segments: b.segs}
	if err := Verify(contextID, parts, res); err != nil {
		return Result{}, err
	}
	return res, nil
}

// slice cuts part p, which does not fit an empty segment, into measured slices. The current
// segment is empty when slice is called.
func (b *builder) slice(pos int, p Part) error {
	start := 0
	for start < len(p.Text) {
		ev := func(end int) artifact.WireEvent {
			return b.wireEvent(p, Alias(p.EventID, p.Revision, p.PartIndex, true, start, end), p.Text[start:end])
		}
		snap := func(e int) int {
			for e > start && e < len(p.Text) && !utf8.RuneStart(p.Text[e]) {
				e--
			}
			return e
		}
		fits := func(end int) (bool, error) {
			if end == start {
				return true, nil
			}
			s, err := b.sizeWith(ev(end))
			return s <= b.limit, err
		}
		lo, hi := start, min(len(p.Text), start+b.limit)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			ok, err := fits(snap(mid))
			if err != nil {
				return err
			}
			if ok {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		end := snap(lo)
		if end == start {
			return ErrTooSmall
		}
		size, err := b.sizeWith(ev(end))
		if err != nil {
			return err
		}
		b.add(ev(end), Event{Alias: ev(end).EventID, PartPos: pos, Start: start, End: end, Sliced: true}, size)
		start = end
		if start < len(p.Text) {
			if err := b.flush(); err != nil {
				return err
			}
		}
	}
	return nil
}

// Verify checks a Result against its input: wire sizes within a single limit are not known
// here, but the wire must decode to exactly the declared events, aliases must be unique per
// segment, and the slices of every part must cover its bytes exactly once, in order.
func Verify(contextID string, parts []Part, r Result) error {
	next := make([]int, len(parts)) // next expected start per part
	last := -1                      // parts must appear in non-decreasing order
	for si, s := range r.Segments {
		var w artifact.WireConversation
		if err := artifact.DecodeStrict(s.Wire, &w); err != nil {
			return err
		}
		if w.ContextID != contextID || len(w.Events) != len(s.Events) {
			return errors.New("segmentation: wire differs from events")
		}
		seen := map[string]bool{}
		for i, e := range s.Events {
			if seen[e.Alias] || w.Events[i].EventID != e.Alias {
				return fmt.Errorf("segmentation: duplicate or mismatching alias in segment %d", si)
			}
			seen[e.Alias] = true
			if e.PartPos < 0 || e.PartPos < last || e.PartPos >= len(parts) {
				return errors.New("segmentation: parts out of order")
			}
			last = e.PartPos
			p := parts[e.PartPos]
			if e.Start != next[e.PartPos] || e.End <= e.Start || e.End > len(p.Text) {
				return errors.New("segmentation: gap or overlap in part coverage")
			}
			if w.Events[i].Text != string(p.Text[e.Start:e.End]) || w.Events[i].Role != p.Role {
				return errors.New("segmentation: wire text differs from part bytes")
			}
			next[e.PartPos] = e.End
		}
	}
	for i, p := range parts {
		if next[i] != len(p.Text) {
			return errors.New("segmentation: part not fully covered")
		}
	}
	return nil
}

// Aliases and canonical texts of a segment for artifact.WriteExport.
func (s Segment) Build(parts []Part) artifact.SegmentBuild {
	sb := artifact.SegmentBuild{SegmentID: s.ID, WireInput: s.Wire, Canonical: map[string][]byte{}}
	for _, e := range s.Events {
		p := parts[e.PartPos]
		sha := artifact.SHA256Hex(p.Text)
		sb.Canonical[sha] = p.Text
		sb.Aliases = append(sb.Aliases, artifact.Alias{Alias: e.Alias, EventID: p.EventID, Revision: p.Revision,
			PartIndex: p.PartIndex, SliceStart: e.Start, SliceEnd: e.End, CanonicalTextSHA256: sha})
	}
	sort.Slice(sb.Aliases, func(i, j int) bool { return sb.Aliases[i].Alias < sb.Aliases[j].Alias })
	return sb
}
