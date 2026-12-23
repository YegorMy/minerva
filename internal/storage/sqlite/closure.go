package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// R1 protection core (RFC-014 section 9). One bounded closure helper is shared by the correction
// guard, deletion-side protection, MemoryHistory and export; later slices reuse it.
//
// The root closure of a belief is the set of source evidence reachable through premises:
//   - the node is a belief ID, and EVERY revision of a visited belief counts (a reference dropped
//     in a later revision never declassifies);
//   - the roots of a node are all rows of belief_evidence of all its revisions;
//   - the edges of a node are all belief premises of all its revisions.
//
// For a correction the roots are its stored guard rows (anchors plus target roots at creation)
// together with the live closure of its targets.
const (
	// closureMaxBeliefs bounds the distinct beliefs visited by one closure.
	closureMaxBeliefs = 4096
	// closureMaxRoots bounds the distinct roots collected by one closure.
	closureMaxRoots = 1 << 16
)

// errClosureUnverified is returned when a protection closure was not fully verified. It fails
// closed: no derived text is released. It wraps ErrDenied so that nothing is revealed.
var errClosureUnverified = fmt.Errorf("protection closure not verified within bound: %w", model.ErrDenied)

type closure struct {
	Roots    []model.EvidenceRef
	Beliefs  []string
	Complete bool // false: a bound was hit and Roots/Beliefs are partial
	Missing  bool // a belief of the closure is missing or quarantined
}

type rootKey struct {
	event      string
	rev        int64
	span       bool
	part       int
	start, end int
}

func keyOf(e model.EvidenceRef) rootKey {
	if e.Span != nil {
		return rootKey{e.Span.EventID, e.Span.Revision, true, e.Span.PartIndex, e.Span.Start, e.Span.End}
	}
	return rootKey{event: e.Event.EventID, rev: e.Event.Revision}
}

func rootFromRow(event string, rev int64, part, start, end sql.NullInt64) model.EvidenceRef {
	if !part.Valid {
		return model.EvidenceRef{Event: &model.SourceRef{EventID: event, Revision: rev}}
	}
	return model.EvidenceRef{Span: &model.SpanRef{EventID: event, Revision: rev, PartIndex: int(part.Int64), Start: int(start.Int64), End: int(end.Int64)}}
}

// beliefClosure walks premises from the seed beliefs within the bounds. Rows of one node are fully
// read before the next query because the store has a single connection.
func beliefClosure(ctx context.Context, q querier, seeds ...string) (closure, error) {
	c := closure{Complete: true}
	seen := map[string]bool{}
	rootSeen := map[rootKey]bool{}
	queue := append([]string(nil), seeds...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		if len(seen) >= closureMaxBeliefs {
			c.Complete = false
			return c, nil
		}
		seen[id] = true
		c.Beliefs = append(c.Beliefs, id)
		var quarantined int
		err := q.QueryRowContext(ctx, "SELECT quarantined FROM beliefs WHERE id=?", id).Scan(&quarantined)
		if errors.Is(err, sql.ErrNoRows) {
			c.Missing = true
			continue
		}
		if err != nil {
			return c, err
		}
		if quarantined != 0 {
			c.Missing = true
		}
		rows, err := q.QueryContext(ctx, "SELECT DISTINCT event_id,event_revision,part_index,utf8_start,utf8_end FROM belief_evidence WHERE belief_id=?", id)
		if err != nil {
			return c, err
		}
		for rows.Next() {
			var ev string
			var rev int64
			var part, start, end sql.NullInt64
			if err := rows.Scan(&ev, &rev, &part, &start, &end); err != nil {
				rows.Close()
				return c, err
			}
			r := rootFromRow(ev, rev, part, start, end)
			if k := keyOf(r); !rootSeen[k] {
				if len(c.Roots) >= closureMaxRoots {
					rows.Close()
					c.Complete = false
					return c, nil
				}
				rootSeen[k] = true
				c.Roots = append(c.Roots, r)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return c, err
		}
		rows, err = q.QueryContext(ctx, "SELECT DISTINCT premise_id,premise_revision FROM belief_premises WHERE belief_id=? AND premise_kind='belief'", id)
		if err != nil {
			return c, err
		}
		var exact []memNode
		for rows.Next() {
			var p memNode
			if err := rows.Scan(&p.id, &p.rev); err != nil {
				rows.Close()
				return c, err
			}
			exact = append(exact, p)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return c, err
		}
		for _, p := range exact {
			// The exact premise revision must exist; the belief ID or head alone is not enough.
			ok, err := beliefRevisionExists(ctx, q, p.id, p.rev)
			if err != nil {
				return c, err
			}
			if !ok {
				c.Missing = true
			}
			queue = append(queue, p.id)
		}
	}
	return c, nil
}

// beliefRevisionExists reports whether the exact revision row of a belief exists.
func beliefRevisionExists(ctx context.Context, q querier, id string, rev int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM belief_revisions WHERE belief_id=? AND revision=?", id, rev).Scan(&n)
	return n > 0, err
}

// correctionClosure returns the roots a correction is protected by: its stored guard rows plus
// the live closure of its target beliefs.
func correctionClosure(ctx context.Context, q querier, id string) (closure, error) {
	rows, err := q.QueryContext(ctx, "SELECT event_id,event_revision,part_index,utf8_start,utf8_end FROM correction_guard WHERE correction_id=?", id)
	if err != nil {
		return closure{}, err
	}
	var guard []model.EvidenceRef
	for rows.Next() {
		var ev string
		var rev int64
		var part, start, end sql.NullInt64
		if err := rows.Scan(&ev, &rev, &part, &start, &end); err != nil {
			rows.Close()
			return closure{}, err
		}
		guard = append(guard, rootFromRow(ev, rev, part, start, end))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return closure{}, err
	}
	rows, err = q.QueryContext(ctx, "SELECT DISTINCT belief_id FROM correction_targets WHERE correction_id=?", id)
	if err != nil {
		return closure{}, err
	}
	var targets []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			rows.Close()
			return closure{}, err
		}
		targets = append(targets, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return closure{}, err
	}
	c, err := beliefClosure(ctx, q, targets...)
	if err != nil {
		return c, err
	}
	seen := map[rootKey]bool{}
	for _, r := range c.Roots {
		seen[keyOf(r)] = true
	}
	for _, r := range guard {
		if k := keyOf(r); !seen[k] {
			if len(c.Roots) >= closureMaxRoots {
				c.Complete = false
				break
			}
			seen[k] = true
			c.Roots = append(c.Roots, r)
		}
	}
	return c, nil
}

func eventOf(e model.EvidenceRef) string {
	if e.Span != nil {
		return e.Span.EventID
	}
	return e.Event.EventID
}

func revOf(e model.EvidenceRef) int64 {
	if e.Span != nil {
		return e.Span.Revision
	}
	return e.Event.Revision
}

type eventInfo struct {
	space   string
	current int64
	deleted bool
}

// eventStateQ is eventState over any querier (usable inside a transaction).
func eventStateQ(ctx context.Context, q querier, eventID string) (eventInfo, error) {
	var d, cd, tomb int
	var info eventInfo
	err := q.QueryRowContext(ctx, `SELECT c.space_id,e.current_revision,e.deleted,c.deleted,
 (SELECT count(*) FROM tombstones t WHERE t.kind='event' AND t.id=e.id)
 FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=?`, eventID).Scan(&info.space, &info.current, &d, &cd, &tomb)
	info.deleted = d != 0 || cd != 0 || tomb != 0
	return info, err
}

// rootsAccess releases a root set only if the caller may read every root event. Denial wins over
// deletion; a deleted or missing root, or a missing exact (event, revision), is ErrDeleted.
func (s *Store) rootsAccess(ctx context.Context, q querier, auth model.Auth, roots []model.EvidenceRef) error {
	events := map[string]bool{}
	for _, r := range roots {
		events[eventOf(r)] = true
	}
	ids := make([]string, 0, len(events))
	for id := range events {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	infos := make(map[string]*eventInfo, len(ids))
	for _, id := range ids {
		info, err := eventStateQ(ctx, q, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue // missing: unavailable, decided below
		}
		if err != nil {
			return err
		}
		infos[id] = &info
		if err := s.authorize(ctx, auth, info.space, policy.SourceRead, id); err != nil {
			return err
		}
	}
	for _, id := range ids {
		if i := infos[id]; i == nil || i.deleted {
			return model.ErrDeleted
		}
	}
	// Exact revisions: the event ID alone is not the root; the named revision row must exist.
	exact := map[[2]any]bool{}
	for _, r := range roots {
		id, rev := eventOf(r), revOf(r)
		if exact[[2]any{id, rev}] {
			continue
		}
		exact[[2]any{id, rev}] = true
		var n int
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM event_revisions WHERE event_id=? AND revision=?", id, rev).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return model.ErrDeleted
		}
	}
	return nil
}

// authorizeBeliefRoots is the read-side R1 check of a belief: its full root closure must be
// complete, present and readable by the caller. Unverified closure releases nothing.
func (s *Store) authorizeBeliefRoots(ctx context.Context, q querier, auth model.Auth, id string) error {
	c, err := beliefClosure(ctx, q, id)
	if err != nil {
		return err
	}
	return s.authorizeClosure(ctx, q, auth, c)
}

// protection is the verdict of the shared R1 core over one root closure. Open, History, Filter
// and Scan all classify through it; none of them re-implements the rules.
type protection int

const (
	protOK         protection = iota
	protDenied                // a root is not readable by the caller (denial wins over deletion)
	protRootGone              // a root event is deleted or missing
	protMissing               // a belief of the closure is missing or quarantined
	protUnverified            // a closure bound was hit: nothing is released
)

func (p protection) err() error {
	switch p {
	case protDenied:
		return model.ErrDenied
	case protRootGone, protMissing:
		return model.ErrDeleted
	case protUnverified:
		return errClosureUnverified
	}
	return nil
}

// classifyClosure decides a complete or partial closure. Only infrastructure errors are returned
// as err.
func (s *Store) classifyClosure(ctx context.Context, q querier, auth model.Auth, c closure) (protection, error) {
	if !c.Complete {
		return protUnverified, nil
	}
	if err := s.rootsAccess(ctx, q, auth, c.Roots); err != nil {
		switch {
		case errors.Is(err, model.ErrDenied):
			return protDenied, nil
		case errors.Is(err, model.ErrDeleted):
			return protRootGone, nil
		}
		return protOK, err
	}
	if c.Missing {
		return protMissing, nil
	}
	return protOK, nil
}

func (s *Store) authorizeClosure(ctx context.Context, q querier, auth model.Auth, c closure) error {
	p, err := s.classifyClosure(ctx, q, auth, c)
	if err != nil {
		return err
	}
	return p.err()
}

func (s *Store) authorizeCorrectionRoots(ctx context.Context, q querier, auth model.Auth, id string) error {
	c, err := correctionClosure(ctx, q, id)
	if err != nil {
		return err
	}
	return s.authorizeClosure(ctx, q, auth, c)
}

// guardOverlaps returns the corrections of space whose guard rows overlap any of roots, except
// the acknowledged ones. Comparison is model.EvidenceOverlaps.
func guardOverlaps(ctx context.Context, q querier, space string, roots []model.EvidenceRef, acked map[string]bool) ([]model.MemoryRef, error) {
	events := map[string]bool{}
	for _, r := range roots {
		events[eventOf(r)] = true
	}
	ids := make([]string, 0, len(events))
	for id := range events {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	hit := map[string]bool{}
	const chunk = 200
	for lo := 0; lo < len(ids); lo += chunk {
		hi := lo + chunk
		if hi > len(ids) {
			hi = len(ids)
		}
		part := ids[lo:hi]
		args := []any{space}
		marks := ""
		for i, id := range part {
			if i > 0 {
				marks += ","
			}
			marks += "?"
			args = append(args, id)
		}
		rows, err := q.QueryContext(ctx, `SELECT g.correction_id,g.event_id,g.event_revision,g.part_index,g.utf8_start,g.utf8_end
 FROM correction_guard g JOIN corrections c ON c.id=g.correction_id WHERE c.space_id=? AND g.event_id IN (`+marks+`)`, args...)
		if err != nil {
			return nil, err
		}
		type grow struct {
			id string
			ev model.EvidenceRef
		}
		var found []grow
		for rows.Next() {
			var cid, ev string
			var rev int64
			var p, st, en sql.NullInt64
			if err := rows.Scan(&cid, &ev, &rev, &p, &st, &en); err != nil {
				rows.Close()
				return nil, err
			}
			found = append(found, grow{cid, rootFromRow(ev, rev, p, st, en)})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, g := range found {
			if acked[g.id] || hit[g.id] {
				continue
			}
			for _, r := range roots {
				if model.EvidenceOverlaps(g.ev, r) {
					hit[g.id] = true
					break
				}
			}
		}
	}
	out := make([]model.MemoryRef, 0, len(hit))
	for id := range hit {
		out = append(out, model.MemoryRef{Kind: model.RefCorrection, ID: id, Revision: 1})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// terminalStatus reports statuses the guard never revives or rewrites.
func terminalStatus(s string) bool {
	switch s {
	case model.StatusRetracted, model.StatusSuperseded, model.StatusArchived, model.StatusExpired:
		return true
	}
	return false
}

// applyGuard decides the stored status of a write whose own roots are incoming, with the
// closure completeness flag. A terminal request under an unacknowledged overlap is ErrConflict;
// a non-terminal non-candidate request becomes candidate on overlap or on an unverified closure.
func applyGuard(requested string, overlaps []model.MemoryRef, complete bool) (string, []model.MemoryRef, error) {
	if len(overlaps) > 0 {
		if terminalStatus(requested) {
			return "", nil, fmt.Errorf("terminal status %s under an unacknowledged correction guard: %w", requested, model.ErrConflict)
		}
		if requested != model.StatusCandidate {
			return model.StatusCandidate, overlaps, nil
		}
		return requested, nil, nil
	}
	if !complete && !terminalStatus(requested) && requested != model.StatusCandidate {
		return model.StatusCandidate, nil, nil
	}
	return requested, nil, nil
}
