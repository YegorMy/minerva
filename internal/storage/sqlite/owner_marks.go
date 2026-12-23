package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

const markColumns = `m.id,m.revision,coalesce(c.merged_into,c.id),m.conversation_id,m.scope,
 m.event_id,m.event_revision,m.active,m.author,m.recorded_at`
const markFrom = ` FROM owner_context_marks m JOIN owner_contexts c ON c.space_id=m.space_id AND c.id=m.context_id `
const markIsHead = ` NOT EXISTS (SELECT 1 FROM owner_context_marks newer WHERE newer.id=m.id AND newer.revision>m.revision)`
const markHasLiveEvidence = ` EXISTS (SELECT 1 FROM events e
 JOIN conversations v ON v.id=m.conversation_id AND v.deleted=0
 JOIN event_revisions r ON r.event_id=e.id AND r.revision=m.event_revision
 WHERE e.id=m.event_id AND e.conversation_id=v.id AND e.deleted=0
 AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id))`

func scanMark(row interface{ Scan(...any) error }) (model.OwnerMark, error) {
	var m model.OwnerMark
	err := row.Scan(&m.ID, &m.Revision, &m.ContextID, &m.ConversationID, &m.Scope, &m.Evidence.EventID, &m.Evidence.Revision, &m.Active, &m.Author, &m.RecordedAt)
	return m, err
}

func (s *Store) WriteOwnerMark(ctx context.Context, auth model.Auth, r model.MarkWrite) (model.OwnerMark, error) {
	var m model.OwnerMark
	if err := r.Validate(); err != nil {
		return m, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, r.ContextID); err != nil {
		return m, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return m, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer tx.Rollback()
	active := r.Action == "attach"
	if active {
		c := wctx{s: s, tx: tx, auth: auth, space: r.SpaceID}
		if err = c.checkEvidence(ctx, model.EvidenceRef{Event: r.Evidence}); err != nil {
			return m, err
		}
		m.ContextID, err = canonicalOwnerContext(ctx, tx, r.SpaceID, r.ContextID)
		if err != nil {
			return m, err
		}
		err = tx.QueryRowContext(ctx, "SELECT conversation_id FROM events WHERE id=?", r.Evidence.EventID).Scan(&m.ConversationID)
		if err != nil {
			return m, err
		}
		m.Scope = r.Scope
		if m.Scope == "" {
			m.Scope = "point"
			if r.OwnConversationID == m.ConversationID {
				m.Scope = "conversation"
			}
		}
		m.Evidence = *r.Evidence
		// Existing marks retain their IDs when a context is merged.
		query := "SELECT " + markColumns + markFrom + " WHERE m.space_id=? AND coalesce(c.merged_into,c.id)=? AND m.scope=? AND m.conversation_id=?"
		args := []any{r.SpaceID, m.ContextID, m.Scope, m.ConversationID}
		if m.Scope == "point" {
			query += " AND m.event_id=? AND m.event_revision=?"
			args = append(args, m.Evidence.EventID, m.Evidence.Revision)
		} else {
			// A removed source no longer supports a conversation mark.
			query += " AND " + markHasLiveEvidence
		}
		query += " AND " + markIsHead + " ORDER BY m.active DESC,m.id LIMIT 1"
		prior, e := scanMark(tx.QueryRowContext(ctx, query, args...))
		switch {
		case e == nil:
			m = prior
		case errors.Is(e, sql.ErrNoRows):
			m.ID = app.NewID("mark")
		default:
			return m, e
		}
	} else {
		m, err = scanMark(tx.QueryRowContext(ctx, "SELECT "+markColumns+markFrom+" WHERE m.space_id=? AND m.id=? ORDER BY revision DESC LIMIT 1", r.SpaceID, r.MarkID))
		if errors.Is(err, sql.ErrNoRows) {
			return m, model.ErrNotFound
		}
		if err != nil {
			return m, err
		}
	}
	if err = s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, m.ContextID); err != nil {
		return model.OwnerMark{}, err
	}
	if err = s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, m.Evidence.EventID); err != nil {
		return model.OwnerMark{}, err
	}
	if m.Revision > 0 && m.Active == active {
		return m, nil
	}
	if r.ExpectedRevision != m.Revision {
		return model.OwnerMark{}, model.ErrConflict
	}
	m.Revision++
	m.Active = active
	m.Author = auth.Principal
	m.RecordedAt = time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `INSERT INTO owner_context_marks
	 (id,revision,space_id,context_id,conversation_id,scope,event_id,event_revision,active,author,recorded_at)
	 VALUES(?,?,?,?,?,?,?,?,?,?,?)`, m.ID, m.Revision, r.SpaceID, m.ContextID, m.ConversationID, m.Scope, m.Evidence.EventID, m.Evidence.Revision, m.Active, m.Author, m.RecordedAt)
	if err != nil {
		return model.OwnerMark{}, err
	}
	if !active && m.Scope == "conversation" {
		if err := pruneConversationTags(ctx, tx, r.SpaceID, m.ConversationID, auth.Principal); err != nil {
			return model.OwnerMark{}, err
		}
	}
	return m, tx.Commit()
}

func (s *Store) FindOwnerMarks(ctx context.Context, auth model.Auth, r model.MarkLookup) (model.MarkPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return model.MarkPage{}, err
	}
	defer tx.Rollback()
	return s.findMarks(ctx, tx, auth, r)
}

func (s *Store) findMarks(ctx context.Context, tx *sql.Tx, auth model.Auth, r model.MarkLookup) (model.MarkPage, error) {
	out := model.MarkPage{Status: "ok", Marks: []model.OwnerMark{}}
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	var err error
	where := "m.space_id=?"
	args := []any{r.SpaceID}
	if r.MarkID != "" {
		where += " AND m.id=?"
		args = append(args, r.MarkID)
	} else {
		out.ConversationID = r.ConversationID
		if r.Evidence != nil {
			c := wctx{s: s, tx: tx, auth: auth, space: r.SpaceID}
			if err = c.checkEvidence(ctx, model.EvidenceRef{Event: r.Evidence}); err != nil {
				return out, err
			}
			if err = tx.QueryRowContext(ctx, "SELECT conversation_id FROM events WHERE id=?", r.Evidence.EventID).Scan(&out.ConversationID); err != nil {
				return out, err
			}
		}
		if err = s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, out.ConversationID); err != nil {
			return out, err
		}
		var live int
		err = tx.QueryRowContext(ctx, "SELECT 1 FROM conversations WHERE id=? AND space_id=? AND deleted=0", out.ConversationID, r.SpaceID).Scan(&live)
		if errors.Is(err, sql.ErrNoRows) {
			out.Status = "not_imported"
			return out, nil
		}
		if err != nil {
			return out, err
		}
		where += " AND m.active=1 AND " + markIsHead + " AND m.conversation_id=?"
		args = append(args, out.ConversationID)
		if r.Evidence == nil {
			where += " AND m.scope='conversation'"
		} else {
			where += " AND (m.scope='conversation' OR (m.event_id=? AND m.event_revision=?))"
			args = append(args, r.Evidence.EventID, r.Evidence.Revision)
		}
	}
	// Removal and deletion must affect both the agent's directory and sleep readers.
	rows, err := tx.QueryContext(ctx, "SELECT "+markColumns+markFrom+" WHERE "+markHasLiveEvidence+" AND "+where+" ORDER BY m.id,m.revision", args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		m, e := scanMark(rows)
		if e != nil {
			return out, e
		}
		if s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, m.Evidence.EventID) == nil && s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, m.ContextID) == nil {
			out.Marks = append(out.Marks, m)
			if r.MarkID == "" {
				switch m.Scope {
				case "conversation":
					out.ConversationContexts = append(out.ConversationContexts, m)
				case "point":
					out.MessageMarks = append(out.MessageMarks, m)
				}
			}
		}
	}
	return out, rows.Err()
}

func (s *ReadStore) FindOwnerMarks(ctx context.Context, auth model.Auth, r model.MarkLookup) (model.MarkPage, error) {
	return s.st.FindOwnerMarks(ctx, auth, r)
}
