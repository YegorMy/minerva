package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

var (
	_ storage.BeliefStore       = (*Store)(nil)
	_ storage.BeliefIndexSource = (*Store)(nil)
)

// SetFreshnessBudget replaces the node budget of the premise walk (default
// model.DefaultFreshnessNodes). It exists for hosts and tests that need a tighter bound.
func (s *Store) SetFreshnessBudget(b model.FreshnessBudget) error {
	if err := b.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.freshness = b.Normalize()
	return nil
}

func (s *Store) freshnessNodes() int {
	return s.freshness.Normalize().MaxNodes
}

// missingFor is the error for an object the caller must not learn about: owners learn that it
// does not exist, everybody else sees a denial.
func missingFor(auth model.Auth) error {
	if auth.Owner {
		return model.ErrNotFound
	}
	return model.ErrDenied
}

func (s *Store) readTx(ctx context.Context) (*sql.Tx, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.db.BeginTx(ctx, nil)
}

// assessment is the verdict of the shared protection and freshness core for one MemoryRef.
// Freshness, the "active" status and being the head are three different things: Freshness is
// decided here; the status is a field of the belief; Head only says which revision is current.
type assessment struct {
	space   string
	head    int64
	fresh   model.Freshness // "" after protectRef means: released, freshness not decided yet
	reasons []string
	roots   []model.EvidenceRef // verified closure roots of a belief (set by protectRef for beliefs)
}

func (a assessment) blocked() bool {
	return a.fresh == model.FreshnessUnavailable || a.fresh == model.FreshnessUnverified
}

// protectRef is the R1 half of the core: access, existence and root protection of one ref.
// Errors are access decisions (ErrDenied, or ErrNotFound for owners) or infrastructure errors.
// A returned assessment with fresh unavailable or unverified means: release no text.
// wantSpace, when set, makes a ref of another space ErrDenied.
func (s *Store) protectRef(ctx context.Context, q querier, auth model.Auth, ref model.MemoryRef, wantSpace string) (assessment, error) {
	var a assessment
	if err := ref.Validate(); err != nil {
		return a, err
	}
	if ref.Kind == model.RefCorrection {
		return s.protectCorrection(ctx, q, auth, ref, wantSpace)
	}
	var quarantined int
	err := q.QueryRowContext(ctx, "SELECT space_id,current_revision,quarantined FROM beliefs WHERE id=?", ref.ID).Scan(&a.space, &a.head, &quarantined)
	if errors.Is(err, sql.ErrNoRows) {
		return assessment{}, missingFor(auth)
	}
	if err != nil {
		return assessment{}, err
	}
	if wantSpace != "" && a.space != wantSpace {
		return assessment{}, model.ErrDenied
	}
	if err := s.authorize(ctx, auth, a.space, policy.MemoryHistory, ref.ID); err != nil {
		return assessment{}, err
	}
	var n int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM belief_revisions WHERE belief_id=? AND revision=?", ref.ID, ref.Revision).Scan(&n); err != nil {
		return assessment{}, err
	}
	if n == 0 {
		return assessment{}, model.ErrNotFound
	}
	c, err := beliefClosure(ctx, q, ref.ID)
	if err != nil {
		return assessment{}, err
	}
	p, err := s.classifyClosure(ctx, q, auth, c)
	if err != nil {
		return assessment{}, err
	}
	a.roots = c.Roots
	switch {
	case p == protDenied:
		return assessment{}, model.ErrDenied
	case quarantined != 0:
		a.fresh, a.reasons = model.FreshnessUnavailable, []string{model.ReasonQuarantined}
	case p == protUnverified:
		a.fresh, a.reasons = model.FreshnessUnverified, []string{model.ReasonTraversalLimit}
	case p == protRootGone:
		a.fresh, a.reasons = model.FreshnessUnavailable, []string{model.ReasonRootUnavailable}
	case p == protMissing:
		a.fresh, a.reasons = model.FreshnessUnavailable, []string{model.ReasonPremiseUnavailable}
	}
	return a, nil
}

func (s *Store) protectCorrection(ctx context.Context, q querier, auth model.Auth, ref model.MemoryRef, wantSpace string) (assessment, error) {
	var a assessment
	var quarantined int
	err := q.QueryRowContext(ctx, "SELECT space_id,quarantined FROM corrections WHERE id=?", ref.ID).Scan(&a.space, &quarantined)
	if errors.Is(err, sql.ErrNoRows) {
		return assessment{}, missingFor(auth)
	}
	if err != nil {
		return assessment{}, err
	}
	if wantSpace != "" && a.space != wantSpace {
		return assessment{}, model.ErrDenied
	}
	if err := s.authorize(ctx, auth, a.space, policy.MemoryHistory, ref.ID); err != nil {
		return assessment{}, err
	}
	a.head = 1
	c, err := correctionClosure(ctx, q, ref.ID)
	if err != nil {
		return assessment{}, err
	}
	p, err := s.classifyClosure(ctx, q, auth, c)
	if err != nil {
		return assessment{}, err
	}
	switch {
	case p == protDenied:
		return assessment{}, model.ErrDenied
	case quarantined != 0:
		a.fresh, a.reasons = model.FreshnessUnavailable, []string{model.ReasonQuarantined}
	case p == protUnverified:
		a.fresh, a.reasons = model.FreshnessUnverified, []string{model.ReasonTraversalLimit}
	case p == protRootGone:
		a.fresh, a.reasons = model.FreshnessUnavailable, []string{model.ReasonRootUnavailable}
	case p == protMissing:
		a.fresh, a.reasons = model.FreshnessUnavailable, []string{model.ReasonPremiseUnavailable}
	}
	return a, nil
}

// assess is protectRef plus the freshness half of the core. Corrections are immutable and revision
// 1: once released they are current.
func (s *Store) assess(ctx context.Context, q querier, auth model.Auth, ref model.MemoryRef, wantSpace string) (assessment, error) {
	a, err := s.protectRef(ctx, q, auth, ref, wantSpace)
	if err != nil || a.blocked() {
		return a, err
	}
	if ref.Kind == model.RefCorrection {
		a.fresh = model.FreshnessCurrent
		return a, nil
	}
	if a.head != ref.Revision {
		a.reasons = append(a.reasons, model.ReasonNotHead)
	}
	corrected, err := revisionCorrected(ctx, q, ref.ID, ref.Revision)
	if err != nil {
		return assessment{}, err
	}
	if corrected {
		a.reasons = append(a.reasons, model.ReasonCorrected)
	}
	w, err := walkPremises(ctx, q, ref, s.freshnessNodes())
	if err != nil {
		return assessment{}, err
	}
	switch {
	case w.unavailable:
		a.fresh, a.reasons = model.FreshnessUnavailable, []string{model.ReasonPremiseUnavailable}
	case w.stale || len(a.reasons) > 0:
		if w.stale {
			a.reasons = append(a.reasons, model.ReasonPremiseStale)
		}
		a.fresh = model.FreshnessStale
	case w.exhausted:
		a.fresh, a.reasons = model.FreshnessUnverified, []string{model.ReasonTraversalLimit}
	default:
		a.fresh = model.FreshnessCurrent
	}
	return a, nil
}

func revisionCorrected(ctx context.Context, q querier, id string, rev int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM correction_targets WHERE belief_id=? AND revision=?", id, rev).Scan(&n)
	return n > 0, err
}

type premiseWalk struct {
	stale, unavailable, exhausted bool
}

type memNode struct {
	id  string
	rev int64
}

// premisesOf reads the exact-revision premises of a belief in order. Rows are fully read before
// the caller issues another query (single connection).
func premisesOf(ctx context.Context, q querier, id string, rev int64) ([]memNode, error) {
	rows, err := q.QueryContext(ctx, "SELECT premise_id,premise_revision FROM belief_premises WHERE belief_id=? AND revision=? AND premise_kind='belief' ORDER BY ord", id, rev)
	if err != nil {
		return nil, err
	}
	var out []memNode
	for rows.Next() {
		var n memNode
		if err := rows.Scan(&n.id, &n.rev); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, n)
	}
	err = rows.Err()
	rows.Close()
	return out, err
}

// walkPremises is the freshness walk (R2): a deterministic BFS over the exact premise revisions
// of ref, bounded by maxNodes visited nodes (the ref itself counts). Exhaustion is reported, never
// treated as success. The first stale premise ends the walk.
func walkPremises(ctx context.Context, q querier, ref model.MemoryRef, maxNodes int) (premiseWalk, error) {
	var w premiseWalk
	visited := map[memNode]bool{{ref.ID, ref.Revision}: true}
	queue := []memNode{{ref.ID, ref.Revision}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		ps, err := premisesOf(ctx, q, cur.id, cur.rev)
		if err != nil {
			return w, err
		}
		for _, p := range ps {
			if visited[p] {
				continue
			}
			if len(visited) >= maxNodes {
				w.exhausted = true
				return w, nil
			}
			visited[p] = true
			var head int64
			var quarantined int
			err := q.QueryRowContext(ctx, "SELECT current_revision,quarantined FROM beliefs WHERE id=?", p.id).Scan(&head, &quarantined)
			if err == nil {
				var ok bool
				if ok, err = beliefRevisionExists(ctx, q, p.id, p.rev); err == nil && !ok {
					w.unavailable = true // the exact premise revision is gone: never current
					return w, nil
				}
			}
			if errors.Is(err, sql.ErrNoRows) {
				w.unavailable = true
				return w, nil
			}
			if err != nil {
				return w, err
			}
			if quarantined != 0 {
				w.unavailable = true
				return w, nil
			}
			corrected, err := revisionCorrected(ctx, q, p.id, p.rev)
			if err != nil {
				return w, err
			}
			if head != p.rev || corrected {
				w.stale = true
				return w, nil
			}
			queue = append(queue, p)
		}
	}
	return w, nil
}

func hasSupports(ctx context.Context, q querier, id string, rev int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM belief_evidence WHERE belief_id=? AND revision=?)+
 (SELECT count(*) FROM belief_premises WHERE belief_id=? AND revision=?)`, id, rev, id, rev).Scan(&n)
	return n > 0, err
}

// OpenMemory returns exactly the requested revision with freshness computed now. Unavailable and
// unverified results carry Freshness and Reasons but no text.
func (s *Store) OpenMemory(ctx context.Context, auth model.Auth, ref model.MemoryRef) (model.MemoryView, error) {
	return s.openMemory(ctx, auth, ref, true)
}

// OpenRevisionForWrite preserves the historical input to existing request digests.
func (s *Store) OpenRevisionForWrite(ctx context.Context, auth model.Auth, ref model.MemoryRef) (model.MemoryView, error) {
	return s.openMemory(ctx, auth, ref, false)
}

func (s *Store) openMemory(ctx context.Context, auth model.Auth, ref model.MemoryRef, currentHome bool) (model.MemoryView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var view model.MemoryView
	tx, err := s.readTx(ctx)
	if err != nil {
		return view, err
	}
	defer tx.Rollback()
	a, err := s.assess(ctx, tx, auth, ref, "")
	if err != nil {
		return view, err
	}
	view = model.MemoryView{Head: a.head, Freshness: a.fresh, Reasons: a.reasons}
	if a.blocked() {
		return view, nil
	}
	if ref.Kind == model.RefCorrection {
		var body []byte
		if err := tx.QueryRowContext(ctx, "SELECT body FROM corrections WHERE id=?", ref.ID).Scan(&body); err != nil {
			return model.MemoryView{}, err
		}
		var c model.Correction
		if err := json.Unmarshal(body, &c); err != nil {
			return model.MemoryView{}, err
		}
		if c.ID == "" {
			return model.MemoryView{Head: 1, Freshness: model.FreshnessUnavailable, Reasons: []string{model.ReasonQuarantined}}, nil
		}
		view.Correction = &c
		view.CanDrillDown = false // Evidence supports beliefs only in this slice
		return view, nil
	}
	var body []byte
	if err := tx.QueryRowContext(ctx, "SELECT body FROM belief_revisions WHERE belief_id=? AND revision=?", ref.ID, ref.Revision).Scan(&body); err != nil {
		return model.MemoryView{}, err
	}
	var b model.Belief
	if err := json.Unmarshal(body, &b); err != nil {
		return model.MemoryView{}, err
	}
	if b.ID == "" { // erased body: never presented as a live empty belief
		return model.MemoryView{Head: a.head, Freshness: model.FreshnessUnavailable, Reasons: []string{model.ReasonQuarantined}}, nil
	}
	if currentHome && b.Note != nil {
		home, err := noteHomeContext(ctx, tx, b.ID)
		if err != nil {
			return model.MemoryView{}, err
		}
		b.HomeContexts = nil
		if home != "" {
			err = s.authorize(ctx, auth, b.SpaceID, policy.MemoryHistory, home)
			if err == nil {
				b.HomeContexts = []string{home}
			} else if !errors.Is(err, model.ErrDenied) {
				return model.MemoryView{}, err
			}
		}
	}
	view.Belief = &b
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT correction_id FROM correction_targets WHERE belief_id=? ORDER BY correction_id", ref.ID)
	if err != nil {
		return model.MemoryView{}, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return model.MemoryView{}, err
		}
		view.Corrections = append(view.Corrections, model.MemoryRef{Kind: model.RefCorrection, ID: id, Revision: 1})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return model.MemoryView{}, err
	}
	view.CanDrillDown, err = hasSupports(ctx, tx, ref.ID, ref.Revision)
	if err != nil {
		return model.MemoryView{}, err
	}
	return view, nil
}

// historyBodies is the R1 gate of every history read: MemoryHistory on the space, not
// quarantined, and the full root closure complete, present and readable. Only then are the
// revision bodies returned, in revision order.
func (s *Store) historyBodies(ctx context.Context, q querier, auth model.Auth, id string, limit int) ([][]byte, error) {
	var space string
	err := q.QueryRowContext(ctx, "SELECT space_id FROM beliefs WHERE id=?", id).Scan(&space)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingFor(auth)
	}
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, auth, space, policy.MemoryHistory, id); err != nil {
		return nil, err
	}
	// Quarantine is decided inside the closure after root access, so a denied root wins over a
	// deleted belief exactly as in OpenMemory.
	if err := s.authorizeBeliefRoots(ctx, q, auth, id); err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, "SELECT body FROM belief_revisions WHERE belief_id=? ORDER BY revision LIMIT ?", id, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := [][]byte{}
	for rows.Next() {
		if len(out) == limit {
			return nil, model.ErrInvalid
		}
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	return out, rows.Err()
}

const beliefHistoryLimit = 10000

// BeliefHistory returns every revision of a belief in order, only if the R1 core releases text.
func (s *Store) BeliefHistory(ctx context.Context, auth model.Auth, id string) ([]model.Belief, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	bodies, err := s.historyBodies(ctx, tx, auth, id, beliefHistoryLimit)
	if err != nil {
		return nil, err
	}
	out := make([]model.Belief, 0, len(bodies))
	for _, body := range bodies {
		var b model.Belief
		if err := json.Unmarshal(body, &b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

const maxFilterRefs = 4096

// MemoryWatermarks returns the monotonic memory and control counters.
func (s *Store) MemoryWatermarks(ctx context.Context, auth model.Auth, space string) (memory, control int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return 0, 0, err
	}
	if err := s.authorize(ctx, auth, space, policy.MemoryHistory, ""); err != nil {
		return 0, 0, err
	}
	return readMemoryControl(ctx, s.db)
}

func readMemoryControl(ctx context.Context, q querier) (memory, control int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT (SELECT value FROM watermarks WHERE name='memory'),(SELECT value FROM watermarks WHERE name='control')`).Scan(&memory, &control)
	return
}

// FilterCurrentMemory runs the same core as OpenMemory for each ref. A ref the caller may not see
// (denied, another space, or unknown) is reported as unavailable with ReasonDenied, so a batch is
// not failed by one bad ref and nothing about existence leaks. Only a caller who may not read the
// space at all gets an error.
func (s *Store) FilterCurrentMemory(ctx context.Context, auth model.Auth, space string, refs []model.MemoryRef) ([]model.MemoryCheck, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, auth, space, policy.MemoryHistory, ""); err != nil {
		return nil, err
	}
	if len(refs) > maxFilterRefs {
		return nil, fmt.Errorf("filter: too many refs: %w", model.ErrInvalid)
	}
	for _, r := range refs {
		if err := r.Validate(); err != nil {
			return nil, err
		}
	}
	tx, err := s.readTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := make([]model.MemoryCheck, len(refs))
	for i, ref := range refs {
		a, err := s.assess(ctx, tx, auth, ref, space)
		switch {
		case errors.Is(err, model.ErrDenied), errors.Is(err, model.ErrNotFound):
			out[i] = model.MemoryCheck{Ref: ref, Freshness: model.FreshnessUnavailable, Reason: model.ReasonDenied}
			continue
		case err != nil:
			return nil, err
		}
		out[i] = model.MemoryCheck{Ref: ref, Head: a.head, Freshness: a.fresh}
		if a.fresh != model.FreshnessCurrent && len(a.reasons) > 0 {
			out[i].Reason = a.reasons[0]
		}
	}
	return out, nil
}

func knownStatus(s string) bool {
	switch s {
	case model.StatusCandidate, model.StatusActive, model.StatusDisputed, model.StatusSuperseded,
		model.StatusRetracted, model.StatusCompleted, model.StatusExpired, model.StatusArchived:
		return true
	}
	return false
}

// ScanBeliefs reads one keyset batch (by belief ID) of the current heads of space together with
// both watermarks in one read transaction. Every head of a known status is a candidate, not only
// the Recall defaults. Heads that are known-ineligible (quarantined, a transitive root deleted or
// missing, a missing exact revision) are counted in Ineligible; heads that are not proven (denied,
// unverified within the closure bound, unknown status, erased body) are counted in Skipped. Neither
// is ever released. Each released item carries the deduplicated roots of the verified R1 closure. MaxItems bounds the heads examined (items plus skipped); MaxBytes
// bounds the loaded body bytes, and a head whose body alone exceeds it is an Oversized item
// without a body.
func (s *Store) ScanBeliefs(ctx context.Context, auth model.Auth, space string, cur model.BeliefCursor, lim model.ScanLimits) (model.BeliefBatch, error) {
	var b model.BeliefBatch
	if lim.MaxItems <= 0 || lim.MaxItems > maxScanItems || lim.MaxBytes <= 0 || lim.MaxBytes > maxScanBytes {
		return b, fmt.Errorf("scan limits out of range: %w", model.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return b, err
	}
	if err := s.authorize(ctx, auth, space, policy.MemoryHistory, ""); err != nil {
		return b, err
	}
	tx, err := s.readTx(ctx)
	if err != nil {
		return b, err
	}
	defer tx.Rollback()
	b.MemoryWatermark, b.ControlWatermark, err = readMemoryControl(ctx, tx)
	if err != nil {
		return model.BeliefBatch{}, err
	}
	b.Items = []model.BeliefBatchItem{}
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.current_revision,b.quarantined,r.status,length(CAST(r.body AS BLOB))
 FROM beliefs b JOIN belief_revisions r ON r.belief_id=b.id AND r.revision=b.current_revision
 WHERE b.space_id=? AND b.id>? ORDER BY b.id LIMIT ?`, space, cur.AfterBeliefID, lim.MaxItems+1)
	if err != nil {
		return model.BeliefBatch{}, err
	}
	type head struct {
		id, status  string
		rev, n      int64
		quarantined bool
	}
	var heads []head
	for rows.Next() {
		var h head
		var q int
		if err := rows.Scan(&h.id, &h.rev, &q, &h.status, &h.n); err != nil {
			rows.Close()
			return model.BeliefBatch{}, err
		}
		h.quarantined = q != 0
		heads = append(heads, h)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return model.BeliefBatch{}, err
	}
	var total int64
	last := ""
	more := false
	for i, h := range heads {
		if i >= lim.MaxItems {
			more = true
			break
		}
		ref := model.MemoryRef{Kind: model.RefBelief, ID: h.id, Revision: h.rev}
		var a assessment
		if h.quarantined {
			b.Ineligible++
			last = h.id
			continue
		}
		a, err = s.protectRef(ctx, tx, auth, ref, space)
		switch {
		case errors.Is(err, model.ErrDenied):
			a, err = assessment{fresh: model.FreshnessUnverified}, nil
		case errors.Is(err, model.ErrNotFound):
			a, err = assessment{fresh: model.FreshnessUnavailable}, nil
		}
		if err != nil {
			return model.BeliefBatch{}, err
		}
		if a.fresh == model.FreshnessUnavailable {
			b.Ineligible++
			last = h.id
			continue
		}
		if a.blocked() || !knownStatus(h.status) {
			b.Skipped++
			last = h.id
			continue
		}
		if h.n > lim.MaxBytes {
			b.Items = append(b.Items, model.BeliefBatchItem{Ref: ref, Oversized: true})
			last = h.id
			continue
		}
		if total+h.n > lim.MaxBytes {
			more = true
			break
		}
		var body []byte
		if err := tx.QueryRowContext(ctx, "SELECT body FROM belief_revisions WHERE belief_id=? AND revision=?", h.id, h.rev).Scan(&body); err != nil {
			return model.BeliefBatch{}, err
		}
		var bel model.Belief
		if err := json.Unmarshal(body, &bel); err != nil {
			return model.BeliefBatch{}, err
		}
		if bel.ID != h.id || bel.Revision != h.rev { // erased or inconsistent body: not released
			b.Skipped++
			last = h.id
			continue
		}
		total += h.n
		b.Items = append(b.Items, model.BeliefBatchItem{Ref: ref, Belief: &bel, Roots: sortedRoots(a.roots)})
		last = h.id
	}
	if more {
		b.Next = &model.BeliefCursor{AfterBeliefID: last}
		if last == "" { // cannot happen (first head always fits), but never loop on an empty cursor
			b.Next = &model.BeliefCursor{AfterBeliefID: cur.AfterBeliefID}
		}
	}
	return b, nil
}

// sortedRoots returns a copy of roots in deterministic order: event_id, revision, part index (-1
// for an event-level root), utf8_start, utf8_end. The input is already deduplicated by the closure.
func sortedRoots(roots []model.EvidenceRef) []model.EvidenceRef {
	out := append([]model.EvidenceRef(nil), roots...)
	key := func(e model.EvidenceRef) (string, int64, int, int, int) {
		if e.Span != nil {
			return e.Span.EventID, e.Span.Revision, e.Span.PartIndex, e.Span.Start, e.Span.End
		}
		return e.Event.EventID, e.Event.Revision, -1, 0, 0
	}
	sort.Slice(out, func(i, j int) bool {
		ai, bi, ci, di, ei := key(out[i])
		aj, bj, cj, dj, ej := key(out[j])
		switch {
		case ai != aj:
			return ai < aj
		case bi != bj:
			return bi < bj
		case ci != cj:
			return ci < cj
		case di != dj:
			return di < dj
		}
		return ei < ej
	})
	return out
}
