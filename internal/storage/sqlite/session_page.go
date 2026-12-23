package sqlite

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// The covering index supplies at most limit+1 keys. Only returned messages
// need a body. The tuple seeks past the previous page even when ordinals tie.
const sessionPageSQL = `SELECT o.event_id,e.current_revision
 FROM session_event_order o CROSS JOIN events e ON e.id=o.event_id
 WHERE o.conversation_id=?`

const sessionSeekSQL = " AND (o.ordinal,o.event_id)<(?,?)"
const sessionOrderSQL = " ORDER BY o.ordinal DESC,o.event_id DESC LIMIT ?"

func (s *Store) sessionPage(ctx context.Context, auth model.Auth, r model.SourceTimelineRequest) (model.SourcePage, error) {
	page := model.SourcePage{Items: []model.SourceMessage{}, ScopeConversations: 1, PathStatus: "session_arrival"}
	limit, remaining := r.Limit, r.MaxBytes
	if limit == 0 {
		limit = 20
	}
	if remaining == 0 {
		remaining = 16384
	}
	query := sessionPageSQL
	args := []any{r.Scope.ConversationID}
	if ref := r.Before; ref != nil {
		space, head, err := s.checkEvent(ctx, s.db, auth, ref.EventID)
		if err != nil {
			return page, err
		}
		if space != r.SpaceID {
			return page, model.ErrDenied
		}
		var ordinal int64
		var conv string
		err = s.db.QueryRowContext(ctx, "SELECT conversation_id,ordinal FROM session_event_order WHERE event_id=?", ref.EventID).Scan(&conv, &ordinal)
		if err != nil {
			return page, err
		}
		if conv != r.Scope.ConversationID {
			return page, model.ErrDenied
		}
		if head != ref.Revision {
			return page, model.ErrConflict
		}
		query += sessionSeekSQL
		args = append(args, ordinal, ref.EventID)
	}
	rows, err := s.db.QueryContext(ctx, query+sessionOrderSQL, append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	var refs []model.SourceRef
	for rows.Next() {
		var ref model.SourceRef
		if err = rows.Scan(&ref.EventID, &ref.Revision); err != nil {
			break
		}
		refs = append(refs, ref)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return page, err
	}
	for _, ref := range refs {
		if len(page.Items) == limit || remaining == 0 {
			break
		}
		e, err := s.navigationEvent(ctx, auth, ref)
		if err != nil {
			return model.SourcePage{}, err
		}
		appendSourceMessage(&page, e, &remaining)
		if page.TruncationReason == "bytes" {
			break
		}
	}
	if n := len(page.Items); n < len(refs) && n > 0 {
		page.NextBefore = &page.Items[n-1].Ref
		page.Truncated = true
		if page.TruncationReason == "" {
			page.TruncationReason = "limit"
			if remaining == 0 {
				page.TruncationReason = "bytes"
			}
		}
	}
	return page, nil
}
