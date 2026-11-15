package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"aluna/minerva/model"
)

func (s *Store) SourceAround(ctx context.Context, auth model.Auth, r model.SourceAroundRequest) (model.SourcePage, error) {
	page := model.SourcePage{Items: []model.SourceMessage{}, ScopeConversations: 1, PathStatus: "ancestry_only"}
	if err := r.Validate(); err != nil {
		return page, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return page, err
	}
	ref := r.Ref
	if r.Span != nil {
		ref = model.SourceRef{EventID: r.Span.EventID, Revision: r.Span.Revision}
	}
	anchor, err := s.navigationEvent(ctx, auth, ref)
	if err != nil {
		return page, err
	}
	if r.Span != nil {
		if _, err := r.Span.Extract(anchor.Parts); err != nil {
			return page, err
		}
	}
	conv, err := loadConvRow(ctx, s.db, anchor.ConversationID)
	if err != nil {
		return page, err
	}
	before, after := r.Before, r.After
	if before == 0 && after == 0 {
		before, after = 10, 10
	}
	// Follow only current parent links in this conversation. No ordinal fallback
	// can silently mix a regeneration sibling into the selected branch.
	parent := func(id string) (model.SourceRef, string, error) {
		ref := model.SourceRef{EventID: id}
		var p string
		err := s.db.QueryRowContext(ctx, `SELECT e.current_revision,COALESCE(json_extract(v.body,'$.parent_id'),'')
 FROM events e JOIN event_revisions v ON v.event_id=e.id AND v.revision=e.current_revision
 WHERE e.id=? AND e.conversation_id=? AND e.deleted=0`, id, conv.ID).Scan(&ref.Revision, &p)
		if errors.Is(err, sql.ErrNoRows) {
			err = model.ErrConflict
		}
		return ref, p, err
	}
	var prev, next []model.SourceRef
	seen := map[string]bool{anchor.ID: true}
	for id := anchor.ParentID; id != "" && len(prev) < before; {
		if seen[id] {
			return page, model.ErrConflict
		}
		seen[id] = true
		ref, p, err := parent(id)
		if err != nil {
			return page, err
		}
		prev = append(prev, ref)
		id = p
	}
	if after > 0 {
		seen = map[string]bool{}
		onPath := false
		for id := conv.Leaf; id != ""; {
			if id == anchor.ID {
				onPath = true
				break
			}
			if seen[id] {
				return page, model.ErrConflict
			}
			seen[id] = true
			ref, p, err := parent(id)
			if err != nil {
				return page, err
			}
			next = append(next, ref)
			if len(next) > after {
				next = next[1:]
			}
			id = p
		}
		if !onPath {
			next = nil
			page.PathStatus = "ancestry_only"
			page.Truncated = true
			page.TruncationReason = "branch"
		} else {
			page.PathStatus = "selected"
		}
	}
	// Leaf-to-anchor order is reversed; prev is nearest-first already.
	for i, j := 0, len(next)-1; i < j; i, j = i+1, j-1 {
		next[i], next[j] = next[j], next[i]
	}
	positions := map[string]int{anchor.ID: len(prev)}
	for i, ref := range prev {
		positions[ref.EventID] = len(prev) - i - 1
	}
	for i, ref := range next {
		positions[ref.EventID] = len(prev) + i + 1
	}
	remaining := r.MaxBytes
	if remaining == 0 {
		remaining = 16384
	}
	appendAnchoredMessage(&page, anchor, r.Span, &remaining)
	// Keep the anchor, then spend the remaining budget on nearest neighbors,
	// alternating before/after. The final response is in conversation order.
	for i := 0; i < len(prev) || i < len(next); i++ {
		if page.TruncationReason == "bytes" {
			break
		}
		var refs []model.SourceRef
		if i < len(prev) {
			refs = append(refs, prev[i])
		}
		if i < len(next) {
			refs = append(refs, next[i])
		}
		for _, ref := range refs {
			e, err := s.navigationEvent(ctx, auth, ref)
			if err != nil {
				return model.SourcePage{}, err
			}
			appendSourceMessage(&page, e, &remaining)
			if page.TruncationReason == "bytes" {
				break
			}
		}
	}
	sort.Slice(page.Items, func(i, j int) bool {
		return positions[page.Items[i].Ref.EventID] < positions[page.Items[j].Ref.EventID]
	})
	return page, nil
}
