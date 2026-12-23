// Package minervaexport reads the current-branch visible parts of imported ChatGPT
// conversations through Minerva's public API and builds an e1-real export from them.
// It never prints or stores text outside the export directory.
package minervaexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/e1/segment"
	"github.com/YegorMy/minerva/model"
)

// Context statuses recorded in the sidecar.
const (
	StatusOK             = "ok"
	StatusEmpty          = "empty"           // no visible text and no attachment
	StatusAttachmentOnly = "attachment_only" // no visible text, attachments present
	StatusNoCurrentPath  = "no_current_path" // conversation has no resolvable current_node
)

// Diagnostics counts what was read and what was left out of one context. It holds no text.
type Diagnostics struct {
	ContextID           string         `json:"context_id"`
	Status              string         `json:"status"`
	EventsOnPath        int            `json:"events_on_path"`
	VisibleParts        int            `json:"visible_parts"`
	VisibleBytes        int            `json:"visible_bytes"`
	ExcludedEvents      map[string]int `json:"excluded_events"`      // "<role>/<event kind>" of events with no visible content
	ExcludedParts       map[string]int `json:"excluded_parts"`       // "<role>/<part kind>" inside visible events
	AssetParts          map[string]int `json:"asset_parts"`          // attachment-like parts by part kind
	MetadataAttachments map[string]int `json:"metadata_attachments"` // message.metadata.attachments by mime type
	Segments            int            `json:"segments"`
	SlicedParts         int            `json:"sliced_parts"`
	Slices              int            `json:"slices"`
}

func newDiagnostics(id string) Diagnostics {
	return Diagnostics{ContextID: id, ExcludedEvents: map[string]int{}, ExcludedParts: map[string]int{},
		AssetParts: map[string]int{}, MetadataAttachments: map[string]int{}}
}

func (d Diagnostics) attachments() int {
	n := 0
	for _, v := range d.AssetParts {
		n += v
	}
	for _, v := range d.MetadataAttachments {
		n += v
	}
	return n
}

var owner = model.Auth{Principal: "e1-export", Owner: true}

// Reader reads one Minerva data directory.
type Reader struct{ svc *minerva.Service }

// OpenReader opens the Minerva store at dataDir (an explicit path, never a default).
func OpenReader(ctx context.Context, dataDir string) (*Reader, error) {
	if dataDir == "" {
		return nil, errors.New("data directory is required")
	}
	svc, err := minerva.Open(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	return &Reader{svc: svc}, nil
}

// Close releases the store.
func (r *Reader) Close() error { return r.svc.Close() }

func visibleRole(role string) bool { return role == "user" || role == "assistant" }
func visibleKind(kind string) bool {
	return kind == "text" || kind == "multimodal_text" || kind == "audio_transcription"
}

// ReadContext returns the visible parts of the current_node path of one conversation, in
// source order, and the diagnostics of everything left out.
func (r *Reader) ReadContext(ctx context.Context, conversationID string) ([]segment.Part, Diagnostics, error) {
	d := newDiagnostics(conversationID)
	conv, err := r.svc.OpenConversation(ctx, owner, conversationID)
	if err != nil {
		return nil, d, fmt.Errorf("conversation %s: %w", conversationID, err)
	}
	if conv.ActiveLeafEventID == "" {
		d.Status = StatusNoCurrentPath
		return nil, d, nil
	}
	var path []model.Event
	seen := map[string]bool{}
	for id := conv.ActiveLeafEventID; id != ""; {
		if seen[id] {
			return nil, d, fmt.Errorf("conversation %s: parent cycle", conversationID)
		}
		seen[id] = true
		ev, err := r.svc.OpenSource(ctx, owner, model.SourceRef{EventID: id})
		if err != nil {
			return nil, d, fmt.Errorf("conversation %s: event on current path: %w", conversationID, err)
		}
		if ev.ConversationID != conversationID {
			return nil, d, fmt.Errorf("conversation %s: path leaves the conversation", conversationID)
		}
		path = append(path, ev)
		id = ev.ParentID
	}
	var parts []segment.Part
	for i := len(path) - 1; i >= 0; i-- {
		ev := path[i]
		d.EventsOnPath++
		countMetadataAttachments(&d, ev.Raw)
		if !visibleRole(ev.Role) || !visibleKind(ev.Kind) {
			d.ExcludedEvents[ev.Role+"/"+ev.Kind]++
			for _, p := range ev.Parts {
				if strings.Contains(p.Kind, "asset_pointer") {
					d.AssetParts[p.Kind]++
				}
			}
			continue
		}
		var tm *string
		if ev.OccurredAt != nil {
			s := ev.OccurredAt.UTC().Format(time.RFC3339Nano)
			tm = &s
		}
		for pi, p := range ev.Parts {
			text, ok := visibleText(p)
			switch {
			case ok && text != "":
				parts = append(parts, segment.Part{EventID: ev.ID, Revision: ev.Revision, PartIndex: pi, Role: ev.Role, Speaker: authorName(ev.Raw), Time: tm, Text: []byte(text)})
				d.VisibleParts++
				d.VisibleBytes += len(text)
			case ok:
				d.ExcludedParts[ev.Role+"/empty_"+p.Kind]++
			case strings.Contains(p.Kind, "asset_pointer"):
				d.AssetParts[p.Kind]++
			default:
				d.ExcludedParts[ev.Role+"/"+p.Kind]++
			}
		}
	}
	switch {
	case len(parts) > 0:
		d.Status = StatusOK
	case d.attachments() > 0:
		d.Status = StatusAttachmentOnly
	default:
		d.Status = StatusEmpty
	}
	return parts, d, nil
}

// visibleText returns the canonical Part.Text of a text or audio_transcription part. The
// ChatGPT adapter (version 2) stores transcripts there, so spans resolve through OpenSpan.
func visibleText(p model.Part) (string, bool) {
	if p.Kind == "text" || p.Kind == "audio_transcription" {
		return p.Text, true
	}
	return "", false
}

// authorName returns author.name of the source message when present.
func authorName(raw json.RawMessage) *string {
	var m struct {
		Author struct {
			Name *string `json:"name"`
		} `json:"author"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Author.Name == nil || *m.Author.Name == "" {
		return nil
	}
	return m.Author.Name
}

func countMetadataAttachments(d *Diagnostics, raw json.RawMessage) {
	var m struct {
		Metadata struct {
			Attachments []struct {
				MimeType string `json:"mime_type"`
				Mime     string `json:"mimeType"`
			} `json:"attachments"`
		} `json:"metadata"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	for _, a := range m.Metadata.Attachments {
		t := a.MimeType
		if t == "" {
			t = a.Mime
		}
		if t == "" {
			t = "unknown"
		}
		d.MetadataAttachments[t]++
	}
}
