package sqlite

// RFC-014 G3 source projection writer: copies already-numbered source rows verbatim into an
// EMPTY store in one transaction. It never re-encodes, re-numbers or re-times anything, never
// touches blobs, and does not go through CommitBatch (which would assign revisions and clocks).

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

var _ storage.ProjectionWriter = (*Store)(nil)

func validateProjection(p storage.Projection) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("projection: "+format+": %w", append(a, model.ErrInvalid)...)
	}
	if p.SpaceID == "" {
		return bad("space is required")
	}
	if err := p.Binding.Validate(); err != nil {
		return err
	}
	arts := map[string]bool{}
	for _, a := range p.Artifacts {
		if a.ID == "" || a.SpaceID != p.SpaceID || arts[a.ID] {
			return bad("artifact placeholder %q", a.ID)
		}
		arts[a.ID] = true
	}
	convs := map[string]bool{}
	for _, c := range p.Conversations {
		if c.ID == "" || c.SpaceID != p.SpaceID || convs[c.ID] {
			return bad("conversation %q", c.ID)
		}
		convs[c.ID] = true
	}
	seen := map[string]bool{}
	for _, e := range p.Events {
		if e.ID == "" || seen[e.ID] || !convs[e.ConversationID] || e.Revision < 1 || !arts[e.ArtifactID] || len(e.Occurrences) == 0 {
			return bad("event %q", e.ID)
		}
		seen[e.ID] = true
		ev, err := decodeEvent(e.Body, e.Raw, e.PartRaw, e.Revision, e.ArtifactID, "")
		if err != nil || ev.ID != e.ID || ev.ConversationID != e.ConversationID {
			return bad("event %q body does not describe the event", e.ID)
		}
		for _, o := range e.Occurrences {
			if !arts[o.ArtifactID] {
				return bad("event %q occurrence artifact %q has no placeholder", e.ID, o.ArtifactID)
			}
		}
	}
	return nil
}

// ImportProjection is owner-only. Emptiness is checked inside the write transaction (BEGIN
// IMMEDIATE), so two concurrent projections into one store cannot both succeed.
func (s *Store) ImportProjection(ctx context.Context, auth model.Auth, p storage.Projection) error {
	if err := s.authorize(ctx, auth, p.SpaceID, policy.IndexRebuild, "projection"); err != nil {
		return err
	}
	if err := validateProjection(p); err != nil {
		return err
	}
	return s.txn(ctx, "import_projection", func(c querier) error {
		for _, table := range []string{"conversations", "events", "event_revisions", "occurrences", "artifacts", "import_runs", "extraction_time_binding", "tombstones"} {
			var n int
			if err := c.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
				return err
			}
			if n != 0 {
				return storage.ErrProjectionNotEmpty
			}
		}
		for _, a := range p.Artifacts {
			if _, err := c.ExecContext(ctx, "INSERT INTO artifacts(id,space_id,digest,size,blob,deleted) VALUES(?,?,?,?,'',0)", a.ID, a.SpaceID, a.Digest, a.Size); err != nil {
				return err
			}
		}
		now := ts(time.Unix(0, 0))
		for _, cv := range p.Conversations {
			if _, err := c.ExecContext(ctx, `INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id) VALUES(?,?,?,?,?,?,?,?)`,
				cv.ID, cv.SpaceID, cv.Provider, cv.Origin, cv.ExternalID, cv.Title, cv.ParentID, cv.ActiveLeafEventID); err != nil {
				return err
			}
			if _, err := c.ExecContext(ctx, `INSERT INTO contexts(id,kind,label,external_provider,external_key,created_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET label=excluded.label`, app.ConversationContextID(cv.ID), model.ContextConversation, cv.Title, cv.Provider, cv.ID, now); err != nil {
				return err
			}
		}
		for _, e := range p.Events {
			if _, err := c.ExecContext(ctx, "INSERT INTO events(id,conversation_id,current_revision) VALUES(?,?,?)", e.ID, e.ConversationID, e.Revision); err != nil {
				return err
			}
			if _, err := c.ExecContext(ctx, "INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES(?,?,?,?,?,?,?)",
				e.ID, e.Revision, e.ArtifactID, e.Digest, string(e.Body), e.Raw, string(e.PartRaw)); err != nil {
				return err
			}
			for _, o := range e.Occurrences {
				if _, err := c.ExecContext(ctx, "INSERT INTO occurrences(event_id,revision,artifact_id,locator,ordinal) VALUES(?,?,?,?,?)", e.ID, e.Revision, o.ArtifactID, o.Locator, o.Ordinal); err != nil {
					return err
				}
			}
			ev, err := decodeEvent(e.Body, e.Raw, e.PartRaw, e.Revision, e.ArtifactID, "")
			if err != nil {
				return err
			}
			if err := indexEvent(ctx, c, p.SpaceID, ev, nil); err != nil {
				return err
			}
		}
		b := p.Binding
		js, err := marshalBinding(b)
		if err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_time_binding(space_id,provider,origin,scope_kind,scope_id,binding_sha256,binding_json,active,created_at) VALUES(?,?,?,?,?,?,?,1,?)`,
			p.SpaceID, b.Provider, b.Origin, b.ScopeKind, b.ScopeID, b.SHA256(), js, now); err != nil {
			return err
		}
		if len(p.Events) > 0 {
			if err := bumpWatermark(ctx, c, "corpus"); err != nil {
				return err
			}
		}
		rows, err := c.QueryContext(ctx, "PRAGMA foreign_key_check")
		if err != nil {
			return err
		}
		violated := rows.Next()
		rows.Close()
		if violated {
			return fmt.Errorf("projection: foreign key violation: %w", model.ErrInvalid)
		}
		return nil
	})
}

func marshalBinding(b model.TimeBinding) (string, error) {
	js, err := json.Marshal(b)
	return string(js), err
}
