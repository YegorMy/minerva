package extract

import (
	"bytes"
	"fmt"
	"os"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
)

// ExportJSONOptions configures ExportJSON.
type ExportJSONOptions struct {
	InPath     string
	OutDir     string
	SnapshotID string
	Suite      string // default e1-synth
}

type jsonEvent struct {
	EventID   string  `json:"event_id"`
	Role      string  `json:"role"`
	Speaker   *string `json:"speaker"`
	Time      *string `json:"time"`
	Text      string  `json:"text"`
	Event     *string `json:"event"`
	Revision  *int64  `json:"revision"`
	PartIndex *int    `json:"part_index"`
}

type jsonConversation struct {
	Language       string      `json:"language"` // accepted and dropped: not part of the wire or the export
	ConversationID string      `json:"conversation_id"`
	ContextID      string      `json:"context_id"`
	FamilyID       *string     `json:"family_id"`
	Events         []jsonEvent `json:"events"`
}

// ExportJSON builds an e1-export/1 directory from a JSON conversation file (one object or a
// list). One segment per conversation; segment_id = conversation_id; family_id defaults to
// context_id. The alias of an event is its event_id as given; its source is (event,
// revision, part_index) when given, else (event_id, 1, 0), covering the whole text.
func ExportJSON(o ExportJSONOptions) (artifact.ExportManifest, error) {
	var zero artifact.ExportManifest
	raw, err := artifact.ReadFileLimited(o.InPath, 256<<20)
	if err != nil {
		return zero, err
	}
	var convs []jsonConversation
	if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '[' {
		err = artifact.DecodeKnown(raw, &convs)
	} else {
		var c jsonConversation
		if err = artifact.DecodeKnown(raw, &c); err == nil {
			convs = []jsonConversation{c}
		}
	}
	if err != nil {
		return zero, err
	}
	if o.SnapshotID == "" {
		return zero, fmt.Errorf("extract: snapshot id is required")
	}
	if o.Suite == "" {
		o.Suite = artifact.SuiteSynth
	}
	b := artifact.ExportBuild{Suite: o.Suite, SnapshotID: o.SnapshotID,
		InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: FrozenInputFormatSHA256}}
	ctxIndex := map[string]int{}
	segs := map[string]bool{}
	for _, c := range convs {
		if c.ConversationID == "" || c.ContextID == "" || len(c.Events) == 0 || segs[c.ConversationID] {
			return zero, fmt.Errorf("extract: conversation needs unique conversation_id, context_id and events")
		}
		segs[c.ConversationID] = true
		fam := c.ContextID
		if c.FamilyID != nil && *c.FamilyID != "" {
			fam = *c.FamilyID
		}
		sb := artifact.SegmentBuild{SegmentID: c.ConversationID, Canonical: map[string][]byte{}}
		wc := artifact.WireConversation{ConversationID: c.ConversationID, ContextID: c.ContextID}
		for _, e := range c.Events {
			if e.EventID == "" || !utf8.ValidString(e.Text) {
				return zero, fmt.Errorf("extract: event needs an id and valid UTF-8 text")
			}
			src, rev, part := e.EventID, int64(1), 0
			if e.Event != nil {
				src = *e.Event
			}
			if e.Revision != nil {
				rev = *e.Revision
			}
			if e.PartIndex != nil {
				part = *e.PartIndex
			}
			text := []byte(e.Text)
			h := artifact.SHA256Hex(text)
			sb.Canonical[h] = text
			sb.Aliases = append(sb.Aliases, artifact.Alias{Alias: e.EventID, EventID: src, Revision: rev, PartIndex: part,
				SliceStart: 0, SliceEnd: len(text), CanonicalTextSHA256: h})
			wc.Events = append(wc.Events, artifact.WireEvent{EventID: e.EventID, Role: e.Role, Speaker: e.Speaker, Time: e.Time, Text: e.Text})
		}
		if sb.WireInput, err = artifact.MarshalWire(wc); err != nil {
			return zero, err
		}
		i, ok := ctxIndex[c.ContextID]
		if !ok {
			i = len(b.Contexts)
			ctxIndex[c.ContextID] = i
			b.Contexts = append(b.Contexts, artifact.ContextBuild{ContextID: c.ContextID, FamilyID: fam})
		} else if b.Contexts[i].FamilyID != fam {
			return zero, fmt.Errorf("extract: context %s has conflicting family ids", c.ContextID)
		}
		b.Contexts[i].Segments = append(b.Contexts[i].Segments, sb)
	}
	if _, err := os.Stat(o.OutDir); err == nil {
		if ents, _ := os.ReadDir(o.OutDir); len(ents) > 0 {
			return zero, fmt.Errorf("extract: output directory is not empty")
		}
	}
	return artifact.WriteExport(o.OutDir, b)
}
