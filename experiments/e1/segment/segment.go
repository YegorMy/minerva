// Package segment adapts production segmentation/1 to laboratory artifacts.
package segment

import (
	"errors"
	"fmt"
	"sort"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	core "github.com/YegorMy/minerva/extraction/segment"
)

// SpecVersion names the segmentation spec; its canonical text and hash go into the G3 manifest.
const SpecVersion = core.SpecVersion

// DefaultSegmentBytes is the default wire-byte limit of one segment.
const DefaultSegmentBytes = core.DefaultSegmentBytes

// Statuses of Build. A context without visible parts is never an empty successful segment.
const (
	StatusOK    = core.StatusOK
	StatusEmpty = core.StatusEmpty
)

// SpecText is the canonical text of segmentation/1. Changing a byte changes SpecSHA256.
const SpecText = core.SpecText

// SpecSHA256 is the hash of SpecText.
func SpecSHA256() string { return core.SpecSHA256() }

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
	return core.Alias(eventID, revision, part, sliced, start, end)
}

// Build cuts parts into segments. contextID is also used as conversation_id in the wire.
func Build(contextID string, parts []Part, segmentBytes int) (Result, error) {
	input := make([]core.Part, len(parts))
	for i, p := range parts {
		input[i] = core.Part(p)
	}
	got, err := core.Build(contextID, input, segmentBytes)
	if err == core.ErrTooSmall {
		return Result{}, ErrTooSmall
	}
	if err != nil {
		return Result{}, err
	}
	result := Result{Status: got.Status}
	if got.Segments != nil {
		result.Segments = make([]Segment, len(got.Segments))
		for i, s := range got.Segments {
			result.Segments[i] = Segment{ID: s.ID, Wire: s.Wire}
			if s.Events != nil {
				result.Segments[i].Events = make([]Event, len(s.Events))
				for j, e := range s.Events {
					result.Segments[i].Events[j] = Event(e)
				}
			}
		}
	}
	return result, nil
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
