package projection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

// PathRow is one current-revision event: the decoded event and the verbatim stored columns.
type PathRow struct {
	Event model.Event
	Row   storage.ProjectionEvent
}

// WalkPath assembles root -> leaf of one conversation. A missing leaf, a missing parent, a parent
// in another conversation or a cycle is path_incomplete: never a truncated successful path.
func WalkPath(leaf, conversationID string, load func(id string) (PathRow, bool, error)) ([]PathRow, error) {
	if leaf == "" {
		return nil, refuse("path_incomplete")
	}
	var rev []PathRow
	seen := map[string]bool{}
	for id := leaf; id != ""; {
		if seen[id] {
			return nil, refuse("path_incomplete")
		}
		seen[id] = true
		row, ok, err := load(id)
		if err != nil {
			return nil, err
		}
		if !ok || row.Event.ConversationID != conversationID {
			return nil, refuse("path_incomplete")
		}
		rev = append(rev, row)
		id = row.Event.ParentID
	}
	path := make([]PathRow, len(rev))
	for i, p := range rev {
		path[len(rev)-1-i] = p
	}
	return path, nil
}

// collected is everything Project writes (and Verify recomputes), derived from one Reader.
type collected struct {
	Space, Provider, Origin string
	Conversations           []model.Conversation
	Events                  []storage.ProjectionEvent
	Artifacts               []storage.ProjectionArtifact
	Entries                 []ConversationEntry
	Counts                  Counts
}

func visibleRow(e model.Event, raw []byte) bool {
	if e.Role != "user" && e.Role != "assistant" {
		return false
	}
	if e.Kind != "text" && e.Kind != "multimodal_text" {
		return false
	}
	return !hiddenFlag(raw)
}

// collect reads the scoped conversations. ids must be sorted. Visible bytes follow the
// definition of the public split manifest (g3/scripts/split.py): non-blank text and
// audio_transcription parts of visible user/assistant text events on the active path, joined
// with LF per conversation.
func collect(ctx context.Context, r *Reader, ids []string) (*collected, error) {
	if len(ids) == 0 {
		return nil, refuse("scope_empty")
	}
	c := &collected{}
	var convs []model.Conversation
	for _, id := range ids {
		cv, err := r.Conversation(ctx, id)
		if errors.Is(err, model.ErrNotFound) {
			return nil, refuse("scope_unknown_id")
		}
		if err != nil {
			return nil, err
		}
		convs = append(convs, cv)
	}
	for _, cv := range convs {
		if cv.SpaceID != convs[0].SpaceID || cv.Provider != convs[0].Provider || cv.Origin != convs[0].Origin {
			return nil, refuse("scope_mixed_origin")
		}
	}
	c.Space, c.Provider, c.Origin = convs[0].SpaceID, convs[0].Provider, convs[0].Origin
	c.Conversations = convs
	arts := map[string]bool{}
	for _, cv := range convs {
		path, err := WalkPath(cv.ActiveLeafEventID, cv.ID, func(id string) (PathRow, bool, error) { return r.Load(ctx, id) })
		if err != nil {
			return nil, err
		}
		total, err := r.EventCount(ctx, cv.ID)
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		var visible []string
		engineParts := 0
		for _, p := range path {
			h.Write([]byte(p.Row.ID + "\x00" + strconv.FormatInt(p.Row.Revision, 10) + "\x00" + p.Row.Digest + "\n"))
			c.Events = append(c.Events, p.Row)
			c.Counts.Occurrences += len(p.Row.Occurrences)
			c.Counts.Parts += len(p.Event.Parts)
			arts[p.Row.ArtifactID] = true
			for _, o := range p.Row.Occurrences {
				arts[o.ArtifactID] = true
			}
			if engineVisibleRole(p.Event) {
				for _, pt := range p.Event.Parts {
					if (pt.Kind == "text" || pt.Kind == "audio_transcription") && pt.Text != "" {
						engineParts++
					}
				}
			}
			if visibleRow(p.Event, p.Row.Raw) {
				for _, pt := range p.Event.Parts {
					if (pt.Kind == "text" || pt.Kind == "audio_transcription") && !blankText(pt.Text) {
						visible = append(visible, pt.Text)
					}
				}
			}
		}
		if len(visible) > 0 {
			n := int64(len(visible) - 1)
			for _, t := range visible {
				n += int64(len(t))
			}
			c.Counts.VisibleBytes += n
		}
		c.Counts.VisibleParts += len(visible)
		c.Counts.EngineVisibleParts += engineParts
		c.Counts.OffPathSkipped += total - len(path)
		c.Entries = append(c.Entries, ConversationEntry{ID: cv.ID, PathEvents: len(path), PathSHA256: hex.EncodeToString(h.Sum(nil))})
	}
	var artIDs []string
	for id := range arts {
		artIDs = append(artIDs, id)
	}
	sort.Strings(artIDs)
	for _, id := range artIDs {
		a, err := r.Artifact(ctx, id)
		if err != nil {
			return nil, err
		}
		if a.SpaceID != c.Space {
			return nil, refuse("artifact_missing")
		}
		c.Artifacts = append(c.Artifacts, a)
	}
	c.Counts.Conversations = len(convs)
	c.Counts.Events = len(c.Events)
	c.Counts.Artifacts = len(c.Artifacts)
	return c, nil
}

// engineVisibleRole follows the engine's visible-parts/1 (user/assistant; text, multimodal_text or
// audio_transcription events), which does not drop hidden events or whitespace-only parts.
func engineVisibleRole(e model.Event) bool {
	return (e.Role == "user" || e.Role == "assistant") && (e.Kind == "text" || e.Kind == "multimodal_text" || e.Kind == "audio_transcription")
}
