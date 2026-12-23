package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
)

func (s *Store) activeHeap(ctx context.Context, auth model.Auth, space string) (string, error) {
	if err := s.readAuth(ctx, auth, space, ""); err != nil {
		return "", err
	}
	var gen string
	err := s.db.QueryRowContext(ctx, "SELECT generation FROM heap_active WHERE space_id=?", space).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return "", model.ErrHeapUnpublished
	}
	return gen, err
}

func (s *Store) heapNode(ctx context.Context, auth model.Auth, space, gen string, level, node int) (model.HeapNode, error) {
	n := model.HeapNode{Level: level, Node: node, Terms: []string{}}
	if level == 0 {
		err := s.db.QueryRowContext(ctx, "SELECT unassigned_count FROM heap_generations WHERE id=?", gen).Scan(&n.Size)
		return n, err
	}
	err := s.db.QueryRowContext(ctx, "SELECT member_count FROM heap_nodes WHERE generation=? AND level=? AND node=?", gen, level, node).Scan(&n.Size)
	if errors.Is(err, sql.ErrNoRows) {
		return n, model.ErrNotFound
	}
	if err != nil {
		return n, err
	}
	if n.Size == 1 {
		n.SingleMessage = true
		return n, nil
	}
	n.Terms, err = s.heapTerms(ctx, auth, space, gen, level, node)
	return n, err
}

// BrowseHeap lists a level or opens one node. Each upper-node page takes a
// bounded sample per child; a leaf page walks exact source references.
func (s *Store) BrowseHeap(ctx context.Context, auth model.Auth, r model.HeapBrowseRequest, open bool) (model.HeapPage, error) {
	var out model.HeapPage
	if err := r.Validate(open); err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	gen, err := s.activeHeap(ctx, auth, r.SpaceID)
	if err != nil {
		return out, err
	}
	out.Generation = gen
	cur := model.HeapCursor{Generation: gen, Level: r.Level, Node: r.Node, AfterNode: -1}
	if r.Cursor != nil {
		if r.Cursor.Generation != gen {
			return out, model.ErrConflict
		}
		cur = *r.Cursor
	}
	limit, remaining := r.Limit, r.MaxBytes
	if limit == 0 {
		limit = 20
	}
	if remaining == 0 {
		remaining = 4096
	}
	if open {
		n, err := s.heapNode(ctx, auth, r.SpaceID, gen, r.Level, *r.Node)
		if err != nil {
			return out, err
		}
		out.Node = &n
		if r.Level <= 1 {
			candidates, err := s.heapCandidates(ctx, gen, r.Level, *r.Node, cur.AfterMember, limit+1)
			if err != nil {
				return out, err
			}
			for i, c := range candidates {
				if i == limit || remaining <= 0 {
					out.Next = &cur
					break
				}
				cur.AfterMember = c.position
				cur.AfterNode = 0
				msg, err := s.heapPreview(ctx, auth, c, &remaining)
				if err != nil {
					return out, err
				}
				if msg != nil {
					out.Examples = append(out.Examples, *msg)
					if r.Level > 0 && len(out.Node.Terms) == 0 && out.Node.PreviewRef == nil {
						out.Node.PreviewRef = &msg.Ref
					}
				}
			}
			return out, nil
		}
	}
	query := "SELECT node FROM heap_nodes WHERE generation=? AND level=? AND node>? ORDER BY node LIMIT ?"
	level := r.Level
	args := []any{gen, level, cur.AfterNode, limit + 1}
	if open {
		level--
		query = "SELECT node FROM heap_nodes WHERE generation=? AND parent_level=? AND parent=? AND level=? AND node>? ORDER BY node LIMIT ?"
		args = []any{gen, r.Level, *r.Node, level, cur.AfterNode, limit + 1}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return out, err
	}
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return out, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	for i, id := range ids {
		if i == limit || remaining <= 0 {
			out.Next = &cur
			break
		}
		cur.AfterNode = id
		n, err := s.heapNode(ctx, auth, r.SpaceID, gen, level, id)
		if err != nil {
			return out, err
		}
		if (open || len(n.Terms) == 0) && n.Size > 0 {
			msg, err := s.heapSample(ctx, auth, gen, n, &remaining)
			if err != nil {
				return out, err
			}
			if msg != nil {
				out.Examples = append(out.Examples, *msg)
				if len(n.Terms) == 0 {
					n.PreviewRef = &msg.Ref
				}
				if open && len(out.Node.Terms) == 0 && out.Node.PreviewRef == nil {
					out.Node.PreviewRef = &msg.Ref
				}
			}
		}
		out.Nodes = append(out.Nodes, n)
	}
	// The visible example may be outside the current child page.
	if open && out.Node.Size > 0 && len(out.Node.Terms) == 0 && out.Node.PreviewRef == nil && remaining > 0 {
		msg, err := s.heapSample(ctx, auth, gen, *out.Node, &remaining)
		if err != nil {
			return out, err
		}
		if msg != nil {
			out.Node.PreviewRef = &msg.Ref
			out.Examples = append(out.Examples, *msg)
		}
	}
	return out, nil
}

func (s *Store) heapSample(ctx context.Context, auth model.Auth, gen string, n model.HeapNode, remaining *int) (*model.SourceMessage, error) {
	leaf := n.Node
	for l := n.Level; l > 1; l-- {
		err := s.db.QueryRowContext(ctx, "SELECT node FROM heap_nodes WHERE generation=? AND parent_level=? AND parent=? AND member_count>0 ORDER BY node LIMIT 1", gen, l, leaf).Scan(&leaf)
		if err != nil {
			return nil, err
		}
	}
	first, err := s.heapCandidates(ctx, gen, 1, leaf, 0, 4)
	if err != nil {
		return nil, err
	}
	for _, c := range first {
		if msg, err := s.heapPreview(ctx, auth, c, remaining); err != nil || msg != nil {
			return msg, err
		}
	}
	return nil, nil
}

type heapCandidate struct {
	ref      model.SourceRef
	position int64
	visible  bool
}

func (s *Store) heapCandidates(ctx context.Context, gen string, level, leaf int, after int64, limit int) ([]heapCandidate, error) {
	var match any
	if level != 0 {
		match = leaf
	}
	args := []any{gen, match, after, limit, gen}
	query := `WITH page AS MATERIALIZED (SELECT event_id,revision,position FROM heap_members WHERE generation=? AND level=1 AND leaf IS ? AND position>? ORDER BY position LIMIT ?)
	 SELECT p.event_id,p.revision,p.position,EXISTS(SELECT 1 FROM heap_current_members m WHERE m.generation=? AND m.event_id=p.event_id)`
	rows, err := s.db.QueryContext(ctx, query+" FROM page p ORDER BY p.position", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []heapCandidate
	for rows.Next() {
		var c heapCandidate
		if err := rows.Scan(&c.ref.EventID, &c.ref.Revision, &c.position, &c.visible); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (s *Store) heapPreview(ctx context.Context, auth model.Auth, c heapCandidate, remaining *int) (*model.SourceMessage, error) {
	if !c.visible {
		return nil, nil
	}
	e, err := s.navigationEvent(ctx, auth, c.ref)
	if errors.Is(err, model.ErrDenied) && ctx.Err() == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	page := model.SourcePage{}
	limit := min(512, *remaining)
	left := limit
	appendSourceMessage(&page, e, &left)
	*remaining -= limit - left
	return &page.Items[0], nil
}

func (s *Store) HeapPath(ctx context.Context, auth model.Auth, r model.HeapPathRequest) (model.HeapPath, error) {
	var out model.HeapPath
	if err := r.Validate(); err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	gen, err := s.activeHeap(ctx, auth, r.SpaceID)
	if err != nil {
		return out, err
	}
	space, head, err := s.checkEvent(ctx, s.db, auth, r.Source.EventID)
	if err != nil {
		return out, err
	}
	if space != r.SpaceID {
		return out, model.ErrDenied
	}
	if head != r.Source.Revision {
		return out, model.ErrConflict
	}
	out.Generation = gen
	var leaf sql.NullInt64
	err = s.db.QueryRowContext(ctx, "SELECT leaf,how FROM heap_current_members WHERE generation=? AND event_id=? AND revision=?", gen, r.Source.EventID, head).Scan(&leaf, &out.How)
	if errors.Is(err, sql.ErrNoRows) {
		out.Status = "outside_snapshot"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if !leaf.Valid {
		out.Status = "unassigned"
		return out, nil
	}
	out.Status = "assigned"
	id := int(leaf.Int64)
	for l := 1; l <= 4; l++ {
		n, err := s.heapNode(ctx, auth, space, gen, l, id)
		if err != nil {
			return out, err
		}
		if len(n.Terms) == 0 {
			if out.Preview == nil {
				remaining := 512
				out.Preview, err = s.heapPreview(ctx, auth, heapCandidate{ref: r.Source, visible: true}, &remaining)
				if err != nil {
					return out, err
				}
			}
			if out.Preview != nil {
				n.PreviewRef = &out.Preview.Ref
			}
		}
		out.Nodes = append(out.Nodes, n)
		if l < 4 {
			if err := s.db.QueryRowContext(ctx, "SELECT parent FROM heap_nodes WHERE generation=? AND level=? AND node=?", gen, l, id).Scan(&id); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}
