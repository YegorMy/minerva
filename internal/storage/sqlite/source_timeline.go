package sqlite

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func (s *Store) SourceTimeline(ctx context.Context, auth model.Auth, r model.SourceTimelineRequest) (model.SourcePage, error) {
	page := model.SourcePage{Items: []model.SourceMessage{}, TimePolicy: "instant_or_calendar_day; unknown/not_after excluded"}
	if err := r.Validate(); err != nil {
		return page, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return page, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.SourceSearch, ""); err != nil {
		return page, err
	}
	conversations, err := s.sourceScope(ctx, s.db, auth, r.SpaceID, r.Scope)
	if err != nil {
		return page, err
	}
	if r.Order == "session_back" {
		return s.sessionPage(ctx, auth, r)
	}
	if r.Order == "branch_back" {
		return s.sourceBranchBack(ctx, auth, r)
	}
	page.ScopeConversations = len(conversations)
	where, args := sourceRestrictions(conversations, r.Scope, r.Provider, r.Role)
	loc := sourceLocation(r.From, r.Until, r.Calendar)
	expr, timeWhere, timeArgs := sourceTimeSQL(r.From, r.Until, loc)
	args = append([]any{r.SpaceID}, args...)
	args = append(args, timeArgs...)
	rows, err := s.db.QueryContext(ctx, `SELECT e.id,e.current_revision FROM events e
 JOIN conversations c ON c.id=e.conversation_id
 JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 LEFT JOIN conversation_workspace cw ON cw.conversation_id=c.id
 WHERE c.space_id=? AND e.deleted=0 AND c.deleted=0`+where+timeWhere+" AND "+expr+" IS NOT NULL ORDER BY "+expr+",e.id LIMIT 5001", args...)
	if err != nil {
		return page, err
	}
	type candidate struct {
		ref model.SourceRef
		at  time.Time
	}
	var refs []model.SourceRef
	for n := 0; rows.Next(); n++ {
		if n == 5000 {
			page.Truncated = true
			page.TruncationReason = "scan_limit"
			break
		}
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
	var found []candidate
	for _, ref := range refs {
		event, err := s.navigationEvent(ctx, auth, ref)
		if errors.Is(err, model.ErrDenied) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return model.SourcePage{}, err
		}
		if !sourceInRange(event, r.From, r.Until, loc) {
			continue
		}
		at, _, ok := sourceInterval(event, loc)
		if ok {
			found = append(found, candidate{ref, at})
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if !found[i].at.Equal(found[j].at) {
			return found[i].at.Before(found[j].at)
		}
		return found[i].ref.EventID < found[j].ref.EventID
	})
	limit := r.Limit
	if limit == 0 {
		limit = 20
	}
	if len(found) > limit {
		found = found[:limit]
		page.Truncated = true
		page.TruncationReason = "limit"
	}
	remaining := r.MaxBytes
	if remaining == 0 {
		remaining = 16384
	}
	for _, c := range found {
		e, err := s.navigationEvent(ctx, auth, c.ref)
		if err != nil {
			return model.SourcePage{}, err
		}
		appendSourceMessage(&page, e, &remaining)
		if page.TruncationReason == "bytes" {
			break
		}
	}
	return page, nil
}
