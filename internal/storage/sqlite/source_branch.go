package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
)

type sourceBranchLink struct {
	ref    model.SourceRef
	parent string
}

const maxSourceBranchDepth = 32768

// An edge stores a parent ID, with no revision. When that parent has multiple
// revisions, use it only if the child's observations name a single one. For
// the selected leaf, start at its head.
func (s *Store) sourceBranchLink(ctx context.Context, q querier, auth model.Auth, conversation, id string, child model.SourceRef) (sourceBranchLink, string, error) {
	_, head, err := s.checkEvent(ctx, q, auth, id)
	if errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrDeleted) {
		return sourceBranchLink{}, "unavailable", nil
	}
	if err != nil {
		return sourceBranchLink{}, "", err
	}
	ref := model.SourceRef{EventID: id, Revision: head}
	if child.EventID != "" && head > 1 {
		var first, last sql.NullInt64
		err = q.QueryRowContext(ctx, `SELECT MIN(p.revision),MAX(p.revision) FROM occurrences c
				JOIN occurrences p ON p.artifact_id=c.artifact_id
				WHERE c.event_id=? AND c.revision=? AND p.event_id=?`, child.EventID, child.Revision, id).Scan(&first, &last)
		if err != nil {
			return sourceBranchLink{}, "", err
		}
		if !first.Valid || first.Int64 != last.Int64 {
			return sourceBranchLink{}, "unproven", nil
		}
		ref.Revision = first.Int64
	}
	link := sourceBranchLink{ref: ref}
	err = q.QueryRowContext(ctx, `SELECT COALESCE(json_extract(v.body,'$.parent_id'),'') FROM events e
		JOIN event_revisions v ON v.event_id=e.id WHERE e.id=? AND e.conversation_id=? AND v.revision=?`,
		id, conversation, ref.Revision).Scan(&link.parent)
	if errors.Is(err, sql.ErrNoRows) {
		return sourceBranchLink{}, "unavailable", nil
	}
	return link, "", err
}

func (s *Store) sourceBranchBack(ctx context.Context, auth model.Auth, r model.SourceTimelineRequest) (model.SourcePage, error) {
	page := model.SourcePage{Items: []model.SourceMessage{}, ScopeConversations: 1, PathStatus: "branch"}
	conv := r.Scope.ConversationID
	var child model.SourceRef
	var id string
	if r.Before != nil {
		if _, _, err := s.checkEvent(ctx, s.db, auth, r.Before.EventID); err != nil {
			return page, err
		}
		e, err := s.navigationRevision(ctx, s.db, *r.Before)
		if err != nil {
			return page, err
		}
		if e.ConversationID != conv {
			return page, model.ErrDenied
		}
		child, id = *r.Before, e.ParentID
	} else {
		c, err := loadConvRow(ctx, s.db, conv)
		if err != nil {
			return page, err
		}
		id = c.Leaf
		if id == "" {
			page.BeforeBoundary = "unproven"
		}
	}
	limit, remaining := r.Limit, r.MaxBytes
	if limit == 0 {
		limit = 20
	}
	if remaining == 0 {
		remaining = 16384
	}
	seen := map[string]bool{child.EventID: true}
	for id != "" && !seen[id] {
		link, boundary, err := s.sourceBranchLink(ctx, s.db, auth, conv, id, child)
		if err != nil {
			return model.SourcePage{}, err
		}
		if boundary != "" {
			page.BeforeBoundary = boundary
			break
		}
		if len(page.Items) == limit || remaining == 0 || page.TruncationReason == "bytes" {
			page.NextBefore, page.Truncated = &child, true
			if page.TruncationReason == "" {
				page.TruncationReason = "limit"
				if remaining == 0 {
					page.TruncationReason = "bytes"
				}
			}
			break
		}
		e, err := s.navigationRevision(ctx, s.db, link.ref)
		if err != nil {
			return model.SourcePage{}, err
		}
		seen[id] = true
		appendSourceMessage(&page, e, &remaining)
		child, id = link.ref, link.parent
	}
	if id != "" && seen[id] {
		page.BeforeBoundary = "unproven"
	}
	if page.BeforeBoundary != "" {
		page.Truncated = true
		if page.TruncationReason == "" {
			page.TruncationReason = "branch"
		}
	}
	return page, nil
}
