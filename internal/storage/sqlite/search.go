package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func searchable(e model.Event) string {
	var b strings.Builder
	for _, p := range e.Parts {
		if model.IndexablePartKind(p.Kind) {
			b.WriteString(p.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// previousBody is the stored revision before replacement, or nil for a new FTS row.
func indexEvent(ctx context.Context, tx execer, space string, e model.Event, previousBody []byte) error {
	text := searchable(e)
	if previousBody != nil {
		var previous model.Event
		if err := json.Unmarshal(previousBody, &previous); err != nil {
			return err
		}
		oldText := searchable(previous)
		if previous.ConversationID == e.ConversationID && oldText == text {
			return nil
		}
		// event_id is UNINDEXED in FTS5. Only scan for a row the old text produced.
		if strings.TrimSpace(oldText) != "" {
			if _, err := tx.ExecContext(ctx, "DELETE FROM event_fts WHERE event_id=?", e.ID); err != nil {
				return err
			}
		}
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO event_fts(event_id,space_id,text) VALUES(?,?,?)", e.ID, space, text)
	return err
}

func literalQuery(s string) (string, error) {
	if len(s) > 4096 {
		return "", fmt.Errorf("query exceeds 4096 bytes: %w", model.ErrInvalid)
	}
	words := strings.Fields(s)
	if len(words) == 0 || len(words) > 32 {
		return "", model.ErrInvalid
	}
	for i, w := range words {
		words[i] = "\"" + strings.ReplaceAll(w, "\"", "\"\"") + "\""
	}
	return strings.Join(words, " AND "), nil
}

func (s *Store) Search(ctx context.Context, auth model.Auth, q model.SearchQuery) (model.SearchPage, error) {
	defer s.lockPrimary(ctx)()
	page := model.SearchPage{Tier: q.Tier, Route: "fts5_literal", Results: []model.Hit{}}
	if err := q.Validate(); err != nil {
		return page, err
	}
	if err := s.ready(); err != nil {
		return page, err
	}
	if err := s.authorize(ctx, auth, q.SpaceID, policy.SourceSearch, ""); err != nil {
		return page, err
	}
	if q.Limit == 0 {
		q.Limit = 20
	}
	if q.Limit < 1 || q.Limit > 100 {
		return page, model.ErrInvalid
	}
	match, err := literalQuery(q.Text)
	highlight := "NULL"
	if q.Scope.HasAnchor() {
		highlight = "highlight(event_fts,2,char(1),char(2))"
	}
	if err != nil {
		return page, err
	}
	conversations, err := s.sourceScope(ctx, s.db, auth, q.SpaceID, q.Scope)
	if err != nil {
		return page, err
	}
	page.ScopeConversations = len(conversations)
	where, args := sourceRestrictions(conversations, q.Scope, q.Provider, q.Role)
	loc := sourceLocation(q.From, q.Until, q.Calendar)
	_, timeWhere, timeArgs := sourceTimeSQL(q.From, q.Until, loc)
	args = append([]any{match, q.SpaceID, q.SpaceID}, args...)
	args = append(args, timeArgs...)
	// Tier belongs to the current event revision. Apply it before the FTS
	// candidate limit; unfiltered legacy queries need no receipt lookup.
	tierJoin, hitTier := "", "''"
	if q.Tier != "" {
		tierJoin = " LEFT JOIN sleep_receipts sr ON sr.event_id=e.id AND sr.revision=e.current_revision "
		switch q.Tier {
		case "short":
			hitTier = "'short'"
			where += " AND " + heapMessageSQL + " AND sr.event_id IS NULL"
		case "long":
			hitTier = "'long'"
			where += " AND " + heapMessageSQL + " AND sr.event_id IS NOT NULL"
		case "all":
			hitTier = "CASE WHEN " + heapMessageSQL + " THEN CASE WHEN sr.event_id IS NULL THEN 'short' ELSE 'long' END ELSE '' END"
		}
	}
	order := "bm25(event_fts),e.id"
	if q.Order != "" {
		direction := "ASC"
		if q.Order == "newest" {
			direction = "DESC"
		}
		order = "minerva_source_order_key(" + sourceStampSQL(loc) + ") " + direction + " NULLS LAST,e.id"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.id,e.current_revision,e.conversation_id,c.title,
 json_extract(r.body,'$.role'),r.body,r.raw,r.part_raw,r.artifact_id,bm25(event_fts),`+highlight+","+hitTier+`
 FROM event_fts JOIN events e ON e.id=event_fts.event_id
 JOIN conversations c ON c.id=e.conversation_id
 JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 LEFT JOIN conversation_workspace cw ON cw.conversation_id=c.id `+tierJoin+`
 WHERE event_fts MATCH ? AND c.space_id=? AND event_fts.space_id=? AND e.deleted=0 AND c.deleted=0
 `+where+timeWhere+` ORDER BY `+order+` LIMIT 5001`, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		scanned++
		if scanned > 5000 {
			page.Truncated = true
			break
		}
		var h model.Hit
		var body, raw, partRaw []byte
		var artifact string
		var marked sql.NullString
		if err := rows.Scan(&h.Ref.EventID, &h.Ref.Revision, &h.ConversationID, &h.Title, &h.Role, &body, &raw, &partRaw, &artifact, &h.Score, &marked, &h.Tier); err != nil {
			return page, err
		}
		if err := s.authorize(ctx, auth, q.SpaceID, policy.SourceRead, h.Ref.EventID); err != nil {
			if ctx.Err() != nil {
				return page, ctx.Err()
			}
			continue
		}
		e, err := decodeEvent(body, raw, partRaw, h.Ref.Revision, artifact, "")
		if err != nil {
			return page, err
		}
		if !sourceInRange(e, q.From, q.Until, loc) {
			continue
		}
		if len(page.Results) == q.Limit {
			page.Truncated = true
			break
		}
		if q.Order != "" || q.Scope.HasAnchor() || q.From != nil || q.Until != nil {
			h.OccurredAt, h.SourceTime = e.OccurredAt, e.SourceTime
		}
		text := searchable(e)
		if marked.Valid {
			h.Span, text = sourceMatchSpan(e, marked.String)
		}
		if len(text) > 1200 {
			text = text[:1200]
			for !utf8.ValidString(text) {
				text = text[:len(text)-1]
			}
		}
		h.Excerpt = text
		h.Author = e.Author
		h.Representation = "canonical_text"
		if h.Span != nil {
			h.Representation = "canonical_span"
		}
		page.Results = append(page.Results, h)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	page.Status = "matches"
	if len(page.Results) == 0 {
		page.Status = "no_matches_in_searched_scope"
	}
	if page.Truncated {
		page.Status = "partial_matches"
		if len(page.Results) == 0 {
			page.Status = "query_limit_reached"
		}
	}
	return page, nil
}

func (s *Store) Rebuild(ctx context.Context, auth model.Auth) error {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return err
	}
	if err := s.authorize(ctx, auth, "", policy.IndexRebuild, ""); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM event_fts"); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.body,r.raw,r.part_raw,e.current_revision,r.artifact_id,c.space_id
 FROM events e JOIN conversations c ON c.id=e.conversation_id
 JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 WHERE e.deleted=0 AND c.deleted=0`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var body, raw, partRaw []byte
		var rev int64
		var artifact, space string
		if err := rows.Scan(&body, &raw, &partRaw, &rev, &artifact, &space); err != nil {
			rows.Close()
			return err
		}
		e, err := decodeEvent(body, raw, partRaw, rev, artifact, "")
		if err != nil {
			rows.Close()
			return err
		}
		if err := indexEvent(ctx, tx, space, e, nil); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if err := audit(ctx, tx, auth.Principal, "index.rebuild", ""); err != nil {
		return err
	}
	return tx.Commit()
}

// execer is the write surface shared by *sql.Tx and the pinned connection of Store.txn.
type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}
