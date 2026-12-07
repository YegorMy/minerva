package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

// eventState reads the access-relevant state of an event. Deletion is the union
// of the event flag, the conversation flag and an event tombstone.
func (s *Store) eventState(ctx context.Context, eventID string) (space string, current int64, deleted bool, err error) {
	var d, cd, tomb int
	err = s.db.QueryRowContext(ctx, `SELECT c.space_id,e.current_revision,e.deleted,c.deleted,
 (SELECT count(*) FROM tombstones t WHERE t.kind='event' AND t.id=e.id)
 FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=?`, eventID).Scan(&space, &current, &d, &cd, &tomb)
	return space, current, d != 0 || cd != 0 || tomb != 0, err
}

// checkEvent applies existence, access and current-deletion checks in an order
// that does not reveal content: unknown events look denied to non-owners.
func (s *Store) checkEvent(ctx context.Context, auth model.Auth, eventID string) (space string, current int64, err error) {
	space, current, deleted, err := s.eventState(ctx, eventID)
	if errors.Is(err, sql.ErrNoRows) {
		if !auth.Owner {
			return "", 0, model.ErrDenied
		}
		return "", 0, model.ErrNotFound
	}
	if err != nil {
		return "", 0, err
	}
	if err := s.authorize(ctx, auth, space, policy.SourceRead, eventID); err != nil {
		return "", 0, err
	}
	if deleted {
		return "", 0, model.ErrDeleted
	}
	return space, current, nil
}

func (s *Store) OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error) {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return model.SpanQuote{}, err
	}
	if ref.EventID == "" {
		return model.SpanQuote{}, model.ErrInvalid
	}
	if _, _, err := s.checkEvent(ctx, auth, ref.EventID); err != nil {
		return model.SpanQuote{}, err
	}
	if err := ref.ValidateShape(); err != nil {
		return model.SpanQuote{}, err
	}
	var body []byte
	err := s.db.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", ref.EventID, ref.Revision).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SpanQuote{}, model.ErrInvalid
	}
	if err != nil {
		return model.SpanQuote{}, err
	}
	var e model.Event
	if err := json.Unmarshal(body, &e); err != nil {
		return model.SpanQuote{}, err
	}
	text, err := ref.Extract(e.Parts)
	if err != nil {
		return model.SpanQuote{}, err
	}
	q := model.SpanQuote{Ref: ref, Text: text, Role: e.Role, Author: e.Author, OccurredAt: e.OccurredAt, SourceTime: e.SourceTime, ConversationID: e.ConversationID}
	err = s.db.QueryRowContext(ctx, "SELECT id FROM contexts WHERE id=?", app.ConversationContextID(e.ConversationID)).Scan(&q.ContextID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.SpanQuote{}, err
	}
	if q.Workspace, err = conversationWorkspace(ctx, s.db, e.ConversationID); err != nil {
		return model.SpanQuote{}, err
	}
	return q, nil
}

func (s *Store) EventHead(ctx context.Context, auth model.Auth, eventID string) (model.EventRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return model.EventRef{}, err
	}
	_, current, err := s.checkEvent(ctx, auth, eventID)
	if err != nil {
		return model.EventRef{}, err
	}
	var body []byte
	if err := s.db.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", eventID, current).Scan(&body); err != nil {
		return model.EventRef{}, err
	}
	var e model.Event
	if err := json.Unmarshal(body, &e); err != nil {
		return model.EventRef{}, err
	}
	return model.EventRef{EventID: eventID, Revision: current, Parts: len(e.Parts)}, nil
}

func (s *Store) LookupOccurrence(ctx context.Context, auth model.Auth, sel model.OccurrenceSelector) (model.SourceRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return model.SourceRef{}, err
	}
	if sel.ArtifactSHA256 == "" || sel.Locator == "" {
		return model.SourceRef{}, model.ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT o.event_id,o.revision FROM occurrences o
 JOIN artifacts a ON a.id=o.artifact_id WHERE a.digest=? AND o.locator=? ORDER BY o.event_id,o.revision`, sel.ArtifactSHA256, sel.Locator)
	if err != nil {
		return model.SourceRef{}, err
	}
	var found []model.SourceRef
	for rows.Next() {
		var r model.SourceRef
		if err := rows.Scan(&r.EventID, &r.Revision); err != nil {
			rows.Close()
			return model.SourceRef{}, err
		}
		found = append(found, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return model.SourceRef{}, err
	}
	// Rows the caller may not read are invisible, as if they did not exist.
	var visible []model.SourceRef
	var denied error
	for _, r := range found {
		space, _, _, err := s.eventState(ctx, r.EventID)
		if err != nil {
			return model.SourceRef{}, err
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, r.EventID); err != nil {
			denied = err
			continue
		}
		visible = append(visible, r)
	}
	switch {
	case len(visible) > 1:
		return model.SourceRef{}, model.ErrAmbiguous
	case len(visible) == 1:
		if _, _, err := s.checkEvent(ctx, auth, visible[0].EventID); err != nil {
			return model.SourceRef{}, err
		}
		return visible[0], nil
	case denied != nil:
		return model.SourceRef{}, denied
	}
	// Deleting an artifact removes its occurrences; report that as deletion.
	var tombs int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM artifacts WHERE digest=? AND deleted=1`, sel.ArtifactSHA256).Scan(&tombs); err != nil {
		return model.SourceRef{}, err
	}
	if tombs > 0 && auth.Owner {
		return model.SourceRef{}, model.ErrDeleted
	}
	if !auth.Owner {
		return model.SourceRef{}, model.ErrDenied
	}
	return model.SourceRef{}, model.ErrNotFound
}

func ensureConversationContext(ctx context.Context, tx execer, c model.Conversation) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO contexts(id,kind,label,external_provider,external_key,created_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET label=excluded.label`, app.ConversationContextID(c.ID), model.ContextConversation, c.Title, c.Provider, c.ID, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// ensureContexts runs on every Open and is idempotent: it creates the root
// context and the context of every conversation that lacks one (anti-join on the
// unique key), so an interrupted upgrade or lost row heals itself.
func (s *Store) ensureContexts(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO contexts(id,kind,label,external_provider,external_key,created_at) VALUES(?,?,?,?,?,?)`,
		app.RootContextID(), model.ContextRoot, "root", "", "", now); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id,c.provider,c.title FROM conversations c
 WHERE NOT EXISTS(SELECT 1 FROM contexts x WHERE x.kind=? AND x.external_provider=c.provider AND x.external_key=c.id)`, model.ContextConversation)
	if err != nil {
		return err
	}
	var missing []model.Conversation
	for rows.Next() {
		var c model.Conversation
		if err := rows.Scan(&c.ID, &c.Provider, &c.Title); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range missing {
		if err := ensureConversationContext(ctx, tx, c); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RootContext(ctx context.Context, auth model.Auth) (model.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return model.Context{}, err
	}
	if auth.Principal == "" {
		return model.Context{}, model.ErrDenied
	}
	return s.readContext(ctx, app.RootContextID())
}

func (s *Store) ContextForConversation(ctx context.Context, auth model.Auth, conversationID string) (model.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return model.Context{}, err
	}
	var space string
	var deleted int
	err := s.db.QueryRowContext(ctx, "SELECT space_id,deleted FROM conversations WHERE id=?", conversationID).Scan(&space, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		if !auth.Owner {
			return model.Context{}, model.ErrDenied
		}
		return model.Context{}, model.ErrNotFound
	}
	if err != nil {
		return model.Context{}, err
	}
	if err := s.authorize(ctx, auth, space, policy.SourceRead, conversationID); err != nil {
		return model.Context{}, err
	}
	if deleted != 0 {
		return model.Context{}, model.ErrDeleted
	}
	return s.readContext(ctx, app.ConversationContextID(conversationID))
}

func (s *Store) readContext(ctx context.Context, id string) (model.Context, error) {
	var c model.Context
	err := s.db.QueryRowContext(ctx, "SELECT id,kind,label,external_provider,external_key FROM contexts WHERE id=?", id).Scan(&c.ID, &c.Kind, &c.Label, &c.ExternalProvider, &c.ExternalKey)
	if errors.Is(err, sql.ErrNoRows) {
		return c, model.ErrNotFound
	}
	return c, err
}

func (s *Store) OpenConversation(ctx context.Context, auth model.Auth, id string) (model.Conversation, error) {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return model.Conversation{}, err
	}
	var c model.Conversation
	var deleted int
	err := s.db.QueryRowContext(ctx, "SELECT id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id,deleted FROM conversations WHERE id=?", id).
		Scan(&c.ID, &c.SpaceID, &c.Provider, &c.Origin, &c.ExternalID, &c.Title, &c.ParentID, &c.ActiveLeafEventID, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		if !auth.Owner {
			return model.Conversation{}, model.ErrDenied
		}
		return model.Conversation{}, model.ErrNotFound
	}
	if err != nil {
		return model.Conversation{}, err
	}
	if err := s.authorize(ctx, auth, c.SpaceID, policy.SourceRead, id); err != nil {
		return model.Conversation{}, err
	}
	if deleted != 0 {
		return model.Conversation{}, model.ErrDeleted
	}
	if c.Workspace, err = conversationWorkspace(ctx, s.db, id); err != nil {
		return model.Conversation{}, err
	}
	return c, nil
}
