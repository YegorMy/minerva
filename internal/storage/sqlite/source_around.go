package sqlite

import (
	"context"
	"errors"
	"sort"

	"github.com/YegorMy/minerva/model"
)

func (s *Store) SourceAround(ctx context.Context, auth model.Auth, r model.SourceAroundRequest) (model.SourcePage, error) {
	page := model.SourcePage{Items: []model.SourceMessage{}, ScopeConversations: 1, PathStatus: "ancestry_only"}
	if err := r.Validate(); err != nil {
		return page, err
	}
	out := page
	err := s.readerSnapshot(ctx, func(q querier) error {
		if err := s.ready(); err != nil {
			return err
		}
		p, err := s.sourceAround(ctx, q, auth, r, page)
		out = p
		return err
	})
	return out, err
}

// sourceAround reads every row through q, one snapshot, and never touches the primary connection.
func (s *Store) sourceAround(ctx context.Context, q querier, auth model.Auth, r model.SourceAroundRequest, page model.SourcePage) (model.SourcePage, error) {
	ref := r.Ref
	if r.Span != nil {
		ref = model.SourceRef{EventID: r.Span.EventID, Revision: r.Span.Revision}
	}
	if _, _, err := s.checkEvent(ctx, q, auth, ref.EventID); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return page, model.ErrSourceAnchorMissing
		}
		return page, err
	}
	anchor, err := s.navigationRevision(ctx, q, ref)
	if errors.Is(err, model.ErrNotFound) {
		return page, model.ErrSourceAnchorMissing
	}
	if err != nil {
		return page, err
	}
	if r.Span != nil {
		if _, err := r.Span.Extract(anchor.Parts); err != nil {
			return page, model.ErrSourceSpan
		}
	}
	conv, err := loadConvRow(ctx, q, anchor.ConversationID)
	if err != nil {
		return page, err
	}
	before, after := r.Before, r.After
	if before == 0 && after == 0 {
		before, after = 10, 10
	}
	var prev, next []model.SourceRef
	seen := map[string]bool{anchor.ID: true}
	child := ref
	for id := anchor.ParentID; id != "" && len(prev) < before; {
		if seen[id] {
			page.BeforeBoundary = "unproven"
			break
		}
		seen[id] = true
		link, boundary, err := s.sourceBranchLink(ctx, q, auth, conv.ID, id, child)
		if err != nil {
			return page, err
		}
		if boundary != "" {
			page.BeforeBoundary = boundary
			break
		}
		prev = append(prev, link.ref)
		child, id = link.ref, link.parent
	}
	if after > 0 {
		seen = map[string]bool{}
		child = model.SourceRef{}
		page.AfterBoundary = "different_branch"
		if conv.Leaf == "" {
			page.AfterBoundary = "unproven"
		}
		for id := conv.Leaf; id != ""; {
			if seen[id] || len(seen) == maxSourceBranchDepth {
				page.AfterBoundary = "unproven"
				break
			}
			seen[id] = true
			link, boundary, err := s.sourceBranchLink(ctx, q, auth, conv.ID, id, child)
			if err != nil {
				return page, err
			}
			if boundary != "" {
				page.AfterBoundary = boundary
				break
			}
			if id == ref.EventID {
				if link.ref == ref {
					page.PathStatus, page.AfterBoundary = "selected", ""
				} else {
					page.AfterBoundary = "unproven"
				}
				break
			}
			next = append(next, link.ref)
			if len(next) > after {
				next = next[1:]
			}
			child, id = link.ref, link.parent
		}
		if page.AfterBoundary != "" {
			next = nil
		}
	}
	if page.BeforeBoundary != "" || page.AfterBoundary != "" {
		page.Truncated, page.TruncationReason = true, "branch"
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
			e, err := s.navigationRevision(ctx, q, ref)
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
