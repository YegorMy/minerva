package sqlite

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// Evidence walks the supports of an exact belief revision with the deterministic traversal
// "bfs/1" (model.EvidenceTraversalVersion):
//
//	queue := [root]; visited := {root}
//	pop node n:
//	  if n is not the root: emit a premise item (Role premise, Via parent, Premise n)
//	  emit one direct item per evidence row of n's exact revision, in ord order (Via n)
//	  for each premise of n's exact revision, in ord order, not yet visited:
//	    if depth(n)+1 > MaxDepth: remember that the walk was depth-limited
//	    else: mark visited and append to the queue
//
// A page is the slice of that sequence after the cursor offset, cut by MaxItems and MaxBytes
// (quote bytes). The sequence is recomputed on every page and access, deletion and the R1 core
// are rechecked each time, so the page reflects the current state. A cursor is bound to the
// principal, space, ref, MaxDepth and the traversal version; offsets only move inside content the
// caller may read right now.
func (s *Store) Evidence(ctx context.Context, auth model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var zero model.EvidenceResult
	if err := req.Validate(); err != nil {
		return zero, err
	}
	if req.Ref.Kind != model.RefBelief {
		return zero, fmt.Errorf("evidence of a %s is not supported: %w", req.Ref.Kind, model.ErrInvalid)
	}
	n := req.Normalize()
	tx, err := s.readTx(ctx)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	a, err := s.protectRef(ctx, tx, auth, req.Ref, "")
	if err != nil {
		return zero, err
	}
	if a.fresh == model.FreshnessUnverified {
		return zero, errClosureUnverified // fail closed: no quote is released
	}
	offset := 0
	if n.Cursor != "" {
		offset, err = decodeEvidenceCursor(n.Cursor, auth.Principal, a.space, n.Ref, n.MaxDepth)
		if err != nil {
			return zero, err
		}
	}
	plan, err := buildEvidencePlan(ctx, tx, n.Ref, n.MaxDepth)
	if err != nil {
		return zero, err
	}
	if offset > len(plan.items) {
		return zero, fmt.Errorf("evidence cursor beyond the walk: %w", model.ErrInvalid)
	}
	res := model.EvidenceResult{Ref: n.Ref, Items: []model.EvidenceItem{}}
	// The protectRef decision covers the whole response: a closed belief (quarantined, a root
	// deleted, a revision missing) yields markers only, never text or metadata from live sources.
	m := &evidenceMaterializer{s: s, q: tx, auth: auth, space: a.space, events: map[string]*eventView{}, closed: a.fresh == model.FreshnessUnavailable}
	bytes := 0
	for i := offset; i < len(plan.items); i++ {
		if len(res.Items) == n.MaxItems {
			res.Truncated, res.TruncationReason = true, model.TruncatedItems
			res.Cursor = encodeEvidenceCursor(auth.Principal, a.space, n.Ref, n.MaxDepth, i)
			break
		}
		it, err := m.item(ctx, plan.items[i])
		if err != nil {
			return zero, err
		}
		q := len(it.Quote)
		if q > n.MaxBytes {
			res.Truncated, res.TruncationReason = true, model.TruncatedOversizedQuote
			res.NoContinuation = fmt.Sprintf("a quote of %d bytes exceeds max_bytes %d and is never truncated; raise max_bytes or open the span", q, n.MaxBytes)
			break
		}
		if bytes+q > n.MaxBytes {
			res.Truncated, res.TruncationReason = true, model.TruncatedBytes
			res.Cursor = encodeEvidenceCursor(auth.Principal, a.space, n.Ref, n.MaxDepth, i)
			break
		}
		bytes += q
		res.Items = append(res.Items, it)
	}
	if !res.Truncated && plan.depthLimited {
		res.Truncated, res.TruncationReason = true, model.TruncatedDepth
		res.NoContinuation = fmt.Sprintf("premises exist beyond max_depth %d; a cursor cannot go deeper, raise max_depth", n.MaxDepth)
	}
	if err := res.Validate(); err != nil {
		return zero, err
	}
	return res, nil
}

type evidenceCursor struct {
	V         string          `json:"v"`
	Principal string          `json:"p"`
	Space     string          `json:"s"`
	Ref       model.MemoryRef `json:"r"`
	MaxDepth  int             `json:"d"`
	Offset    int             `json:"o"`
}

func encodeEvidenceCursor(principal, space string, ref model.MemoryRef, maxDepth, offset int) string {
	b, _ := json.Marshal(evidenceCursor{model.EvidenceTraversalVersion, principal, space, ref, maxDepth, offset})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeEvidenceCursor(c, principal, space string, ref model.MemoryRef, maxDepth int) (int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return 0, fmt.Errorf("evidence cursor: %w", model.ErrInvalid)
	}
	var cur evidenceCursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		return 0, fmt.Errorf("evidence cursor: %w", model.ErrInvalid)
	}
	if cur.V != model.EvidenceTraversalVersion || cur.Principal != principal || cur.Space != space ||
		cur.Ref != ref || cur.MaxDepth != maxDepth || cur.Offset < 0 {
		return 0, fmt.Errorf("evidence cursor does not belong to this request: %w", model.ErrInvalid)
	}
	return cur.Offset, nil
}

type planItem struct {
	role    string
	depth   int
	via     model.MemoryRef
	ev      *model.EvidenceRef
	premise *model.MemoryRef
}

type evidencePlan struct {
	items        []planItem
	depthLimited bool
}

const (
	maxEvidenceNodes = 1 << 16
	maxEvidencePlan  = 1 << 17
)

func buildEvidencePlan(ctx context.Context, q querier, root model.MemoryRef, maxDepth int) (evidencePlan, error) {
	var plan evidencePlan
	type entry struct {
		ref   model.MemoryRef
		depth int
		via   model.MemoryRef
	}
	visited := map[memNode]bool{{root.ID, root.Revision}: true}
	queue := []entry{{ref: root}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > 0 {
			p := cur.ref
			plan.items = append(plan.items, planItem{role: "premise", depth: cur.depth, via: cur.via, premise: &p})
		}
		rows, err := q.QueryContext(ctx, "SELECT event_id,event_revision,part_index,utf8_start,utf8_end FROM belief_evidence WHERE belief_id=? AND revision=? ORDER BY ord", cur.ref.ID, cur.ref.Revision)
		if err != nil {
			return plan, err
		}
		for rows.Next() {
			var ev string
			var rev int64
			var part, start, end sql.NullInt64
			if err := rows.Scan(&ev, &rev, &part, &start, &end); err != nil {
				rows.Close()
				return plan, err
			}
			e := rootFromRow(ev, rev, part, start, end)
			plan.items = append(plan.items, planItem{role: "direct", depth: cur.depth, via: cur.ref, ev: &e})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return plan, err
		}
		ps, err := premisesOf(ctx, q, cur.ref.ID, cur.ref.Revision)
		if err != nil {
			return plan, err
		}
		for _, p := range ps {
			if visited[p] {
				continue
			}
			if cur.depth+1 > maxDepth {
				plan.depthLimited = true
				continue
			}
			visited[p] = true
			queue = append(queue, entry{ref: model.MemoryRef{Kind: model.RefBelief, ID: p.id, Revision: p.rev}, depth: cur.depth + 1, via: cur.ref})
		}
		if len(visited) > maxEvidenceNodes || len(plan.items) > maxEvidencePlan {
			return plan, fmt.Errorf("evidence walk exceeds its bound: %w", model.ErrInvalid)
		}
	}
	return plan, nil
}

type eventView struct {
	unavailable string
	event       model.Event
	provider    string
	contextID   string
	workspace   *model.Workspace
}

type evidenceMaterializer struct {
	s      *Store
	q      querier
	auth   model.Auth
	space  string
	events map[string]*eventView
	closed bool // the requested belief is unavailable: every item is an Unavailable marker
}

// loadEvent classifies one source event for the caller: missing, denied, deleted, or readable
// with its metadata. Denial wins over deletion, as in the R1 core.
func (m *evidenceMaterializer) loadEvent(ctx context.Context, id string, rev int64) (*eventView, error) {
	key := fmt.Sprintf("%s\x00%d", id, rev)
	if v, ok := m.events[key]; ok {
		return v, nil
	}
	v := &eventView{}
	m.events[key] = v
	info, err := eventStateQ(ctx, m.q, id)
	if errors.Is(err, sql.ErrNoRows) {
		v.unavailable = "missing"
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	if info.space != m.space {
		v.unavailable = "denied"
		return v, nil
	}
	if err := m.s.authorize(ctx, m.auth, info.space, policy.SourceRead, id); err != nil {
		if errors.Is(err, model.ErrDenied) {
			v.unavailable = "denied"
			return v, nil
		}
		return nil, err
	}
	if info.deleted {
		v.unavailable = "deleted"
		return v, nil
	}
	var body []byte
	err = m.q.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", id, rev).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		v.unavailable = "missing"
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &v.event); err != nil {
		return nil, err
	}
	if err := m.q.QueryRowContext(ctx, "SELECT provider FROM conversations WHERE id=?", v.event.ConversationID).Scan(&v.provider); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	err = m.q.QueryRowContext(ctx, "SELECT id FROM contexts WHERE id=?", app.ConversationContextID(v.event.ConversationID)).Scan(&v.contextID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if v.workspace, err = conversationWorkspace(ctx, m.q, v.event.ConversationID); err != nil {
		return nil, err
	}
	return v, nil
}

func (m *evidenceMaterializer) item(ctx context.Context, p planItem) (model.EvidenceItem, error) {
	it := model.EvidenceItem{Role: p.role, Depth: p.depth, Via: p.via, Premise: p.premise}
	if m.closed {
		if p.ev != nil {
			if p.ev.Span != nil {
				sp := *p.ev.Span
				it.Span = &sp
			} else {
				se := *p.ev.Event
				it.Event = &se
			}
		}
		it.Unavailable = "deleted"
		return it, nil
	}
	if p.premise != nil {
		var quarantined int
		err := m.q.QueryRowContext(ctx, "SELECT quarantined FROM beliefs WHERE id=?", p.premise.ID).Scan(&quarantined)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			it.Unavailable = "missing"
		case err != nil:
			return it, err
		case quarantined != 0:
			it.Unavailable = "deleted"
		default:
			ok, err := beliefRevisionExists(ctx, m.q, p.premise.ID, p.premise.Revision)
			if err != nil {
				return it, err
			}
			if !ok {
				it.Unavailable = "missing"
			}
		}
		return it, nil
	}
	var eventID string
	var rev int64
	if p.ev.Span != nil {
		sp := *p.ev.Span
		it.Span = &sp
		eventID, rev = sp.EventID, sp.Revision
	} else {
		se := *p.ev.Event
		it.Event = &se
		eventID, rev = se.EventID, se.Revision
	}
	v, err := m.loadEvent(ctx, eventID, rev)
	if err != nil {
		return it, err
	}
	if v.unavailable != "" {
		it.Unavailable = v.unavailable
		return it, nil
	}
	if it.Span != nil {
		quote, err := it.Span.Extract(v.event.Parts)
		if err != nil {
			it.Unavailable = "missing"
			return it, nil
		}
		it.Quote = quote
	}
	it.Actor = v.event.Role
	it.OccurredAt = v.event.OccurredAt
	it.ConversationID = v.event.ConversationID
	it.ContextID = v.contextID
	it.Workspace = v.workspace
	it.Provider = v.provider
	return it, nil
}
