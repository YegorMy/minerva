package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

var _ storage.BeliefWriter = (*Store)(nil)

// digest of a canonical request: the scheme name is part of the hashed bytes, so one payload
// under two schemes never collides.
func schemeDigest(scheme string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(scheme))
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sortedAcks(refs []model.MemoryRef) []model.MemoryRef {
	if len(refs) == 0 {
		return nil
	}
	out := append([]model.MemoryRef(nil), refs...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// canonicalWrite is the digest form of a BeliefWrite: attribution normalised, Acknowledges (a
// set) sorted. Evidence, premises and supersedes keep their order.
func canonicalWrite(w model.BeliefWrite) model.BeliefWrite {
	w = w.Normalize()
	w.Acknowledges = sortedAcks(w.Acknowledges)
	return w
}

type wctx struct {
	s     *Store
	tx    querier
	auth  model.Auth
	space string
	now   time.Time
}

// missing is the error for an object the caller cannot be told about: owners learn it does not
// exist, everybody else sees a denial.
func (c *wctx) missing() error {
	if c.auth.Owner {
		return model.ErrNotFound
	}
	return model.ErrDenied
}

type storedWrite struct {
	Transition *model.TaskTransitionReceipt
	Ref        model.MemoryRef
	Status     string
	Forced     []model.MemoryRef
	Scope      model.Scope
	Supersedes []model.MemoryRef
}

// loadHead reads the head of a belief of the write's space.
func (c *wctx) loadHead(ctx context.Context, id string) (cur int64, quarantined, legacy bool, err error) {
	var space string
	var q, l int
	err = c.tx.QueryRowContext(ctx, "SELECT space_id,current_revision,quarantined,legacy FROM beliefs WHERE id=?", id).Scan(&space, &cur, &q, &l)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, c.missing()
	}
	if err != nil {
		return 0, false, false, err
	}
	if space != c.space {
		return 0, false, false, model.ErrDenied
	}
	return cur, q != 0, l != 0, nil
}

// checkEvidence verifies one evidence ref: exact event revision exists in the write's space,
// is not deleted, passes SourceRead, and a span extracts from the stored part.
func (c *wctx) checkEvidence(ctx context.Context, e model.EvidenceRef) error {
	if err := e.Validate(); err != nil {
		return err
	}
	var eventID string
	var rev int64
	if e.Span != nil {
		eventID, rev = e.Span.EventID, e.Span.Revision
	} else {
		eventID, rev = e.Event.EventID, e.Event.Revision
	}
	if rev <= 0 {
		return fmt.Errorf("evidence needs an exact event revision: %w", model.ErrInvalid)
	}
	info, err := eventStateQ(ctx, c.tx, eventID)
	if errors.Is(err, sql.ErrNoRows) {
		return c.missing()
	}
	if err != nil {
		return err
	}
	if info.space != c.space {
		return model.ErrDenied
	}
	if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, eventID); err != nil {
		return err
	}
	if info.deleted {
		return model.ErrDeleted
	}
	var body []byte
	err = c.tx.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", eventID, rev).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	if err != nil {
		return err
	}
	if e.Span != nil {
		var ev model.Event
		if err := json.Unmarshal(body, &ev); err != nil {
			return err
		}
		if _, err := e.Span.Extract(ev.Parts); err != nil {
			return err
		}
	}
	return nil
}

// checkBeliefRef verifies a premise or supersedes reference: an existing revision of a live
// belief in the same space. Premises must additionally be readable (MemoryHistory plus every
// inherited root), because the new text derives from them.
func (c *wctx) checkBeliefRef(ctx context.Context, r model.MemoryRef, derive bool) error {
	_, quarantined, _, err := c.loadHead(ctx, r.ID)
	if err != nil {
		return err
	}
	if quarantined {
		return model.ErrDeleted
	}
	var n int
	if err := c.tx.QueryRowContext(ctx, "SELECT count(*) FROM belief_revisions WHERE belief_id=? AND revision=?", r.ID, r.Revision).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return model.ErrNotFound
	}
	if derive {
		if err := c.s.authorize(ctx, c.auth, c.space, policy.MemoryHistory, r.ID); err != nil {
			return err
		}
		if err := c.s.authorizeBeliefRoots(ctx, c.tx, c.auth, r.ID); err != nil {
			return err
		}
	}
	return nil
}

// checkAcks validates acknowledged corrections: existing, same space, visible to the caller.
func (c *wctx) checkAcks(ctx context.Context, refs []model.MemoryRef) (map[string]bool, error) {
	acked := map[string]bool{}
	for _, r := range refs {
		var space string
		var q int
		err := c.tx.QueryRowContext(ctx, "SELECT space_id,quarantined FROM corrections WHERE id=?", r.ID).Scan(&space, &q)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, c.missing()
		}
		if err != nil {
			return nil, err
		}
		if space != c.space {
			return nil, model.ErrDenied
		}
		if err := c.s.authorize(ctx, c.auth, c.space, policy.MemoryHistory, r.ID); err != nil {
			return nil, err
		}
		// An unavailable correction (quarantined, erased, or with inaccessible roots) cannot be
		// acknowledged; its guard rows stay in force.
		if q != 0 {
			return nil, model.ErrDeleted
		}
		if err := c.s.authorizeCorrectionRoots(ctx, c.tx, c.auth, r.ID); err != nil {
			return nil, err
		}
		acked[r.ID] = true
	}
	return acked, nil
}

// beliefWrite performs one canonical belief write inside the transaction. implicit names the
// correction a Revise is creating (acknowledged without being stored yet).
func (c *wctx) beliefWrite(ctx context.Context, w model.BeliefWrite, implicit string) (storedWrite, error) {
	var out storedWrite
	w = w.Normalize()
	var noteContext string
	if w.InheritNoteHome && w.Note != nil && w.ID != "" {
		home, err := noteHomeContext(ctx, c.tx, w.ID)
		if err != nil {
			return out, err
		}
		w.HomeContexts = nil
		if home != "" {
			w.HomeContexts = []string{home}
		}
	}
	if w.Note != nil && len(w.HomeContexts) != 0 {
		if w.Note.SelfAssigned && w.Note.Assignee != c.auth.Principal {
			return out, model.ErrDenied
		}
		var err error
		noteContext, err = canonicalOwnerContext(ctx, c.tx, c.space, w.HomeContexts[0])
		if err != nil {
			return out, err
		}
		if err = c.s.authorize(ctx, c.auth, c.space, policy.MemoryWrite, noteContext); err != nil {
			return out, err
		}
		w.HomeContexts = []string{noteContext}
	}
	id, rev := w.ID, int64(1)
	if id == "" {
		id = app.NewID("bel")
	} else {
		cur, quarantined, _, err := c.loadHead(ctx, id)
		if err != nil {
			return out, err
		}
		if quarantined {
			return out, model.ErrDeleted
		}
		if cur != w.ExpectedRevision {
			return out, &model.ConflictError{Current: model.MemoryRef{Kind: model.RefBelief, ID: id, Revision: cur}}
		}
		var oldContext, oldKind, selfAssignee string
		var wasNote bool
		err = c.tx.QueryRowContext(ctx, `SELECT coalesce(o.merged_into,o.id,''),r.body->'$.note' IS NOT NULL,r.record_kind,
			CASE WHEN r.body->>'$.note.self_assigned'=1 THEN coalesce(r.body->>'$.note.assignee','') ELSE '' END
			FROM belief_revisions r LEFT JOIN context_notes n ON n.belief_id=r.belief_id
			LEFT JOIN owner_contexts o ON o.id=n.context_id WHERE r.revision=? AND r.belief_id=?`, cur, id).Scan(&oldContext, &wasNote, &oldKind, &selfAssignee)
		if err != nil {
			return out, err
		}
		if wasNote != (w.Note != nil) || oldContext != noteContext {
			return out, model.ErrConflict
		}
		if wasNote && model.TaskKind(oldKind) {
			if selfAssignee != "" && c.auth.Principal != selfAssignee {
				return out, model.ErrDenied
			}
			if err := c.s.authorize(ctx, c.auth, c.space, policy.MemoryHistory, id); err != nil {
				return out, err
			}
			if err := c.s.authorizeBeliefRoots(ctx, c.tx, c.auth, id); err != nil {
				return out, err
			}
		}
		rev = cur + 1
	}
	var assigned []string
	if w.Note != nil && model.TaskKind(w.RecordKind) && w.ID != "" {
		var err error
		assigned, err = currentTaskTagIDs(ctx, c.tx, w.ID)
		if err != nil {
			return out, err
		}
		if w.InheritNoteTags {
			note := *w.Note
			note.TagIDs = assigned
			w.Note = &note
		}
	}
	if noteContext != "" && len(w.Note.TagIDs) > 0 {
		idsNow := slices.Clone(w.Note.TagIDs)
		for i, id := range idsNow {
			actual, err := canonicalTaskTag(ctx, c.tx, c.space, id)
			if err != nil {
				return out, err
			}
			idsNow[i] = actual
		}
		slices.Sort(idsNow)
		note := *w.Note
		note.TagIDs = slices.Compact(idsNow)
		w.Note = &note
		ids, err := json.Marshal(w.Note.TagIDs)
		if err != nil {
			return out, err
		}
		var found int
		err = c.tx.QueryRowContext(ctx, `SELECT count(*) FROM task_tags WHERE space_id=? AND id IN (SELECT value FROM json_each(?))
 AND (context_id=? OR id IN (SELECT local_id FROM current_task_tags WHERE item_id=?))`, c.space, string(ids), noteContext, w.ID).Scan(&found)
		if err != nil {
			return out, err
		}
		if found != len(w.Note.TagIDs) {
			return out, model.ErrTaskTagContext
		}
	}
	for _, e := range w.Evidence {
		if err := c.checkEvidence(ctx, e); err != nil {
			return out, err
		}
	}
	premiseIDs := []string{}
	seenP := map[string]bool{}
	for _, p := range w.Premises {
		if err := c.checkBeliefRef(ctx, p, true); err != nil {
			return out, err
		}
		if !seenP[p.ID] {
			seenP[p.ID] = true
			premiseIDs = append(premiseIDs, p.ID)
		}
	}
	for _, sp := range w.Supersedes {
		if err := c.checkBeliefRef(ctx, sp, false); err != nil {
			return out, err
		}
	}
	// Basis rules re-checked against the supports actually verified.
	switch w.Basis {
	case model.BasisReported, model.BasisObserved:
		if len(w.Evidence) == 0 {
			return out, fmt.Errorf("basis %s needs evidence: %w", w.Basis, model.ErrInvalid)
		}
	case model.BasisInferred:
		if len(w.Evidence) == 0 && len(w.Premises) == 0 {
			return out, fmt.Errorf("basis inferred needs evidence or premises: %w", model.ErrInvalid)
		}
	}
	pc, err := beliefClosure(ctx, c.tx, premiseIDs...)
	if err != nil {
		return out, err
	}
	// Premise cycle: the new revision may not be reachable from its own premises. The traversal is
	// bounded; exhausting the bound rejects.
	if !pc.Complete {
		return out, fmt.Errorf("premise traversal exceeds bound: %w", model.ErrInvalid)
	}
	if w.ID != "" {
		for _, b := range pc.Beliefs {
			if b == w.ID {
				return out, fmt.Errorf("premise cycle: %w", model.ErrInvalid)
			}
		}
	}
	acked, err := c.checkAcks(ctx, w.Acknowledges)
	if err != nil {
		return out, err
	}
	if implicit != "" {
		acked[implicit] = true
	}
	incoming := append([]model.EvidenceRef(nil), w.Evidence...)
	incoming = append(incoming, pc.Roots...)
	overlaps, err := guardOverlaps(ctx, c.tx, c.space, incoming, acked)
	if err != nil {
		return out, err
	}
	status, forced, err := applyGuard(w.Status, overlaps, pc.Complete)
	if err != nil {
		return out, err
	}
	b := model.Belief{
		ID: id, SpaceID: c.space, Revision: rev, Statement: w.Statement, StatementLang: w.StatementLang,
		RecordKind: w.RecordKind, Attribution: w.Attribution, Basis: w.Basis, Status: status, Scope: w.Scope,
		Note: w.Note, TaskLinks: w.TaskLinks, HomeContexts: w.HomeContexts, Evidence: w.Evidence, Premises: w.Premises, Supersedes: w.Supersedes,
		ValidFrom: w.ValidFrom, ValidUntil: w.ValidUntil, OccurredAt: w.OccurredAt, RecordedAt: c.now,
		ValidFromPrecision: w.ValidFromPrecision, ValidUntilPrecision: w.ValidUntilPrecision, OccurredAtPrecision: w.OccurredAtPrecision,
		Author: c.auth.Principal, Confidence: w.Confidence, Reason: w.Reason,
	}
	body, err := json.Marshal(b)
	if err != nil {
		return out, err
	}
	// A canonical revision on a legacy-created belief ends the legacy projection: the old
	// WriteMemory wrapper could not express its fields. Protection (roots of every revision) stays.
	if _, err := c.tx.ExecContext(ctx, `INSERT INTO beliefs(id,space_id,current_revision,legacy) VALUES(?,?,?,0)
 ON CONFLICT(id) DO UPDATE SET current_revision=excluded.current_revision, legacy=0`, id, c.space, rev); err != nil {
		return out, err
	}
	if w.Note != nil {
		if w.Note.Pinned && status == model.StatusActive {
			_, err = c.tx.ExecContext(ctx, "INSERT OR IGNORE INTO memo_pins(space_id,belief_id) VALUES(?,?)", c.space, id)
		} else if rev > 1 {
			_, err = c.tx.ExecContext(ctx, "DELETE FROM memo_pins WHERE space_id=? AND belief_id=?", c.space, id)
		}
		if err != nil {
			return out, err
		}
	}
	if rev == 1 && noteContext != "" {
		if err := c.firstPlacement(ctx, placedBeliefKind(w.RecordKind), id, noteContext, w.PlacementSource); err != nil {
			return out, err
		}
		if _, err := c.tx.ExecContext(ctx, "INSERT INTO context_notes(belief_id,space_id,context_id) VALUES(?,?,?)", id, c.space, noteContext); err != nil {
			return out, err
		}
	}
	if _, err := c.tx.ExecContext(ctx, `INSERT INTO belief_revisions(belief_id,revision,body,status,basis,record_kind,attribution,author,recorded_at)
 VALUES(?,?,?,?,?,?,?,?,?)`, id, rev, string(body), status, string(w.Basis), w.RecordKind, string(w.Attribution), b.Author, c.now.Format(time.RFC3339Nano)); err != nil {
		return out, err
	}
	if w.Note != nil && model.TaskKind(w.RecordKind) && !slices.Equal(assigned, w.Note.TagIDs) {
		for _, old := range assigned {
			if !slices.Contains(w.Note.TagIDs, old) {
				if _, err := changeLocalTag(ctx, c.tx, c.space, "task", id, old, "untag", c.auth.Principal, nil); err != nil {
					return out, err
				}
			}
		}
		for _, tag := range w.Note.TagIDs {
			if !slices.Contains(assigned, tag) {
				if _, err := changeLocalTag(ctx, c.tx, c.space, "task", id, tag, "tag", c.auth.Principal, nil); err != nil {
					return out, err
				}
			}
		}
	}
	for i, e := range w.Evidence {
		var err error
		if e.Span != nil {
			_, err = c.tx.ExecContext(ctx, `INSERT INTO belief_evidence(belief_id,revision,ord,event_id,event_revision,part_index,utf8_start,utf8_end) VALUES(?,?,?,?,?,?,?,?)`,
				id, rev, i, e.Span.EventID, e.Span.Revision, e.Span.PartIndex, e.Span.Start, e.Span.End)
		} else {
			_, err = c.tx.ExecContext(ctx, `INSERT INTO belief_evidence(belief_id,revision,ord,event_id,event_revision) VALUES(?,?,?,?,?)`,
				id, rev, i, e.Event.EventID, e.Event.Revision)
		}
		if err != nil {
			return out, err
		}
	}
	for i, p := range w.Premises {
		if _, err := c.tx.ExecContext(ctx, `INSERT INTO belief_premises(belief_id,revision,ord,premise_kind,premise_id,premise_revision) VALUES(?,?,?,?,?,?)`,
			id, rev, i, string(p.Kind), p.ID, p.Revision); err != nil {
			return out, err
		}
	}
	for _, sp := range w.Supersedes {
		if _, err := c.tx.ExecContext(ctx, `INSERT INTO belief_supersedes(belief_id,revision,target_id,target_revision) VALUES(?,?,?,?)`,
			id, rev, sp.ID, sp.Revision); err != nil {
			return out, err
		}
	}
	if w.TaskLinks != nil {
		if err = c.applyTaskLinks(ctx, id, *w.TaskLinks); err != nil {
			return out, err
		}
	} else if rev > 1 && w.Note != nil && !model.TaskKind(w.RecordKind) {
		var linked bool
		if err = c.tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM task_links WHERE space_id=? AND (left_id=? OR right_id=?))", c.space, id, id).Scan(&linked); err != nil {
			return out, err
		}
		if linked {
			return out, model.ErrLinkedTaskKind
		}
	}
	var transition *model.TaskTransitionReceipt
	if w.Note != nil {
		transition, err = c.taskTransition(ctx, b, w.Transition)
		if err != nil {
			return out, err
		}
	}
	return storedWrite{Ref: model.MemoryRef{Kind: model.RefBelief, ID: id, Revision: rev}, Status: status, Forced: forced, Scope: w.Scope, Supersedes: w.Supersedes, Transition: transition}, nil
}

// replayLookup returns the stored receipt of (principal, request) or sql.ErrNoRows.
func replayLookup(ctx context.Context, tx querier, principal, request string) (digest, scheme, kind, receipt string, err error) {
	err = tx.QueryRowContext(ctx, "SELECT digest,scheme,kind,receipt FROM request_receipts WHERE principal=? AND request_id=?", principal, request).Scan(&digest, &scheme, &kind, &receipt)
	return
}

func putReceipt(ctx context.Context, tx querier, principal, request, digest, scheme, kind string, receipt any) error {
	b, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO request_receipts(principal,request_id,digest,scheme,kind,receipt) VALUES(?,?,?,?,?,?)", principal, request, digest, scheme, kind, string(b))
	return err
}

// rememberOpts selects the side effects of rememberTx. Remember sets both flags; an apply
// leaves them off and bumps the memory watermark once per transaction itself.
type rememberOpts struct {
	AgentNote           *model.AgentNoteWrite
	Now                 time.Time
	BumpMemoryWatermark bool
	Audit               bool
}

// rememberTx is the body of Remember without lock, begin or commit (P2.3a D2): authorize,
// normalize, validate, belief_v1 digest, replay lookup, canonical write, receipt and the optional
// watermark/audit. The caller owns the transaction, so several members can share one.
func (s *Store) rememberTx(ctx context.Context, c querier, auth model.Auth, w model.BeliefWrite, o rememberOpts) (model.BeliefReceipt, error) {
	var zero model.BeliefReceipt
	if err := s.authorize(ctx, auth, w.SpaceID, policy.MemoryWrite, w.ID); err != nil {
		return zero, err
	}
	w = w.Normalize()
	if err := w.ValidateForRemember(); err != nil {
		return zero, err
	}
	scheme := model.DigestBeliefV1
	var request any = canonicalWrite(w)
	if o.AgentNote != nil {
		scheme, request = model.DigestAgentNoteV1, o.AgentNote.Normalize()
	}
	digest, err := schemeDigest(scheme, request)
	if err != nil {
		return zero, err
	}
	prior, oldScheme, kind, receipt, err := replayLookup(ctx, c, auth.Principal, w.RequestID)
	if err == nil {
		if oldScheme != scheme || kind != "belief" || prior != digest {
			return zero, model.ErrConflict
		}
		return s.replayBeliefReceipt(ctx, c, auth, w.SpaceID, receipt)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return zero, err
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	wc := &wctx{s: s, tx: c, auth: auth, space: w.SpaceID, now: now.UTC()}
	res, err := wc.beliefWrite(ctx, w, "")
	if err != nil {
		return zero, err
	}
	r := model.BeliefReceipt{Ref: res.Ref, Status: res.Status, ForcedCandidate: res.Forced, Transition: res.Transition}
	if err := putReceipt(ctx, c, auth.Principal, w.RequestID, digest, scheme, "belief", r); err != nil {
		return zero, err
	}
	if o.BumpMemoryWatermark {
		if err := bumpWatermark(ctx, c, "memory"); err != nil {
			return zero, err
		}
	}
	if o.Audit {
		if err := audit(ctx, c, auth.Principal, "belief.remember", res.Ref.ID); err != nil {
			return zero, err
		}
	}
	return r, nil
}

// Remember writes one belief revision.
func (s *Store) Remember(ctx context.Context, auth model.Auth, w model.BeliefWrite) (model.BeliefReceipt, error) {
	return s.remember(ctx, auth, w, nil)
}

func (s *Store) RememberAgentNote(ctx context.Context, auth model.Auth, r model.AgentNoteWrite, w model.BeliefWrite) (model.BeliefReceipt, error) {
	if r.SpaceID != w.SpaceID || r.RequestID != w.RequestID || r.ID != w.ID {
		return model.BeliefReceipt{}, model.ErrInvalid
	}
	return s.remember(ctx, auth, w, &r)
}

func (s *Store) remember(ctx context.Context, auth model.Auth, w model.BeliefWrite, note *model.AgentNoteWrite) (model.BeliefReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var zero model.BeliefReceipt
	if err := s.ready(); err != nil {
		return zero, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	r, err := s.rememberTx(ctx, tx, auth, w, rememberOpts{AgentNote: note, Now: time.Now(), BumpMemoryWatermark: true, Audit: true})
	if err != nil {
		return zero, err
	}
	if note != nil && !model.TaskKind(w.RecordKind) {
		r.PinUsage, err = s.pinUsage(ctx, tx, auth, *note, r.Ref.ID)
		if err != nil {
			return zero, err
		}
	}
	if err := tx.Commit(); err != nil {
		return zero, err
	}
	return r, nil
}

func (s *Store) ReplayAgentNote(ctx context.Context, auth model.Auth, r model.AgentNoteWrite, belief *model.BeliefWrite) (*model.BeliefReceipt, error) {
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, r.ID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	prior, scheme, kind, receipt, err := replayLookup(ctx, tx, auth.Principal, r.RequestID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	wantScheme := model.DigestAgentNoteV1
	var request any = r.Normalize()
	if belief != nil {
		wantScheme, request = model.DigestBeliefV1, canonicalWrite(*belief)
	}
	digest, err := schemeDigest(wantScheme, request)
	if err != nil {
		return nil, err
	}
	if scheme != wantScheme || kind != "belief" || prior != digest {
		return nil, model.ErrConflict
	}
	got, err := s.replayBeliefReceipt(ctx, tx, auth, r.SpaceID, receipt)
	if err != nil {
		return nil, err
	}
	if wantScheme == model.DigestAgentNoteV1 && r.TransitionSource == nil {
		got.PinUsage, err = s.pinUsage(ctx, tx, auth, r, got.Ref.ID)
		if err != nil {
			return nil, err
		}
	}
	return &got, nil
}

func (s *Store) replayBeliefReceipt(ctx context.Context, q querier, auth model.Auth, space, receipt string) (model.BeliefReceipt, error) {
	var r model.BeliefReceipt
	if err := json.Unmarshal([]byte(receipt), &r); err != nil {
		return r, err
	}
	wc := &wctx{s: s, tx: q, auth: auth, space: space}
	if _, quarantined, _, err := wc.loadHead(ctx, r.Ref.ID); err != nil {
		return model.BeliefReceipt{}, err
	} else if quarantined {
		return model.BeliefReceipt{}, model.ErrDeleted
	}
	if err := s.authorize(ctx, auth, space, policy.MemoryHistory, r.Ref.ID); err != nil {
		return model.BeliefReceipt{}, err
	}
	if err := s.authorizeBeliefRoots(ctx, q, auth, r.Ref.ID); err != nil {
		return model.BeliefReceipt{}, err
	}
	project, err := noteHomeContext(ctx, q, r.Ref.ID)
	if err != nil {
		return model.BeliefReceipt{}, err
	}
	if project != "" {
		if err := s.authorize(ctx, auth, space, policy.MemoryWrite, project); err != nil {
			return model.BeliefReceipt{}, err
		}
	}
	if r.Transition != nil {
		t, err := scanTaskTransition(q.QueryRowContext(ctx, "SELECT "+taskTransitionColumns+" FROM task_transitions WHERE task_id=? AND number=?", r.Ref.ID, r.Transition.Number))
		if err != nil {
			return model.BeliefReceipt{}, err
		}
		if err := s.redactTaskTransition(ctx, q, auth, space, &t); err != nil {
			return model.BeliefReceipt{}, err
		}
		if t.SourceState == "" {
			return model.BeliefReceipt{}, model.ErrDenied
		}
		r.Transition.SourceState = t.SourceState
	}
	r.Replayed = true
	return r, nil
}

func sameScope(a, b model.Scope) bool {
	if a.Global != b.Global || a.Note != b.Note || len(a.Entities) != len(b.Entities) {
		return false
	}
	for i := range a.Entities {
		if a.Entities[i] != b.Entities[i] {
			return false
		}
	}
	return true
}

// Revise stores a correction and its writes atomically.
func (s *Store) Revise(ctx context.Context, auth model.Auth, r model.ReviseRequest) (model.CorrectionReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var zero model.CorrectionReceipt
	if err := s.ready(); err != nil {
		return zero, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, ""); err != nil {
		return zero, err
	}
	// Validate the original request first: a nested SpaceID must be empty or the outer one, and
	// must not be silently corrected (R2).
	if err := r.Validate(); err != nil {
		return zero, err
	}
	// Every nested write and every correction target is authorized as a standalone Remember of
	// that object would be (R1); a refusal happens before any state is touched.
	for _, w := range r.Writes {
		if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, w.ID); err != nil {
			return zero, err
		}
	}
	for _, t := range r.Correction.Targets {
		if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, t.ID); err != nil {
			return zero, err
		}
	}
	canon := r
	canon.Writes = make([]model.BeliefWrite, len(r.Writes))
	for i, w := range r.Writes {
		w.SpaceID = r.SpaceID
		w = canonicalWrite(w)
		canon.Writes[i] = w
	}
	if err := canon.Validate(); err != nil {
		return zero, err
	}
	digest, err := schemeDigest(model.DigestReviseV1, canon)
	if err != nil {
		return zero, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	prior, scheme, kind, receipt, err := replayLookup(ctx, tx, auth.Principal, r.RequestID)
	if err == nil {
		if scheme != model.DigestReviseV1 || kind != "correction" || prior != digest {
			return zero, model.ErrConflict
		}
		var cr model.CorrectionReceipt
		if err := json.Unmarshal([]byte(receipt), &cr); err != nil {
			return zero, err
		}
		var space string
		var q int
		if err := tx.QueryRowContext(ctx, "SELECT space_id,quarantined FROM corrections WHERE id=?", cr.Correction.ID).Scan(&space, &q); err != nil {
			return zero, err
		}
		if space != r.SpaceID {
			return zero, model.ErrDenied
		}
		if err := s.authorize(ctx, auth, space, policy.MemoryHistory, cr.Correction.ID); err != nil {
			return zero, err
		}
		if q != 0 {
			return zero, model.ErrDeleted
		}
		if err := s.authorizeCorrectionRoots(ctx, tx, auth, cr.Correction.ID); err != nil {
			return zero, err
		}
		cr.Replayed = true
		return cr, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return zero, err
	}
	c := &wctx{s: s, tx: tx, auth: auth, space: r.SpaceID, now: time.Now().UTC()}
	cw := r.Correction
	targetBeliefs := []string{}
	for _, t := range cw.Targets {
		cur, quarantined, _, err := c.loadHead(ctx, t.ID)
		if err != nil {
			return zero, err
		}
		if quarantined {
			return zero, model.ErrDeleted
		}
		if cur != t.Revision {
			return zero, &model.ConflictError{Current: model.MemoryRef{Kind: model.RefBelief, ID: t.ID, Revision: cur}}
		}
		if err := s.authorize(ctx, auth, c.space, policy.MemoryHistory, t.ID); err != nil {
			return zero, err
		}
		if err := s.authorizeBeliefRoots(ctx, tx, auth, t.ID); err != nil {
			return zero, err
		}
		targetBeliefs = append(targetBeliefs, t.ID)
	}
	for _, a := range cw.Anchors {
		if err := c.checkEvidence(ctx, a); err != nil {
			return zero, err
		}
	}
	tc, err := beliefClosure(ctx, tx, targetBeliefs...)
	if err != nil {
		return zero, err
	}
	if !tc.Complete {
		return zero, fmt.Errorf("target root closure exceeds bound: %w", model.ErrInvalid)
	}
	corrID := app.NewID("cor")
	stored := make([]storedWrite, 0, len(canon.Writes))
	for _, w := range canon.Writes {
		res, err := c.beliefWrite(ctx, w, corrID)
		if err != nil {
			return zero, err
		}
		stored = append(stored, res)
	}
	// Outcome is verified against what the guard actually stored; any mismatch rolls back all.
	for _, t := range cw.Targets {
		var head *storedWrite
		for i := range stored {
			if stored[i].Ref.ID == t.ID {
				head = &stored[i]
			}
		}
		if head == nil {
			return zero, fmt.Errorf("no write for target %s: %w", t.ID, model.ErrConflict)
		}
		ok := false
		switch cw.Outcome {
		case model.OutcomeNarrowed:
			ok = sameScope(head.Scope, *cw.Scope)
		case model.OutcomeRetracted:
			ok = head.Status == model.StatusRetracted
		case model.OutcomeUncertain:
			ok = head.Status == model.StatusDisputed
		case model.OutcomeReplaced:
			ok = head.Status == model.StatusSuperseded
			sup := false
			for _, o := range stored {
				for _, x := range o.Supersedes {
					if x == t {
						sup = true
					}
				}
			}
			ok = ok && sup
		}
		if !ok {
			return zero, fmt.Errorf("outcome %s not realised for %s after the guard: %w", cw.Outcome, t.ID, model.ErrConflict)
		}
	}
	resulting := make([]model.MemoryRef, len(stored))
	for i, st := range stored {
		resulting[i] = st.Ref
	}
	corr := model.Correction{ID: corrID, SpaceID: r.SpaceID, Targets: cw.Targets, Anchors: cw.Anchors, Rejected: cw.Rejected,
		Corrected: cw.Corrected, Outcome: cw.Outcome, Scope: cw.Scope, Reason: cw.Reason, Author: auth.Principal,
		RecordedAt: c.now, Resulting: resulting}
	body, err := json.Marshal(corr)
	if err != nil {
		return zero, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO corrections(id,space_id,body,outcome,author,recorded_at) VALUES(?,?,?,?,?,?)",
		corrID, r.SpaceID, string(body), string(cw.Outcome), auth.Principal, c.now.Format(time.RFC3339Nano)); err != nil {
		return zero, err
	}
	for _, t := range cw.Targets {
		if _, err := tx.ExecContext(ctx, "INSERT INTO correction_targets(correction_id,belief_id,revision) VALUES(?,?,?)", corrID, t.ID, t.Revision); err != nil {
			return zero, err
		}
	}
	guard := append([]model.EvidenceRef(nil), cw.Anchors...)
	guard = append(guard, tc.Roots...)
	seen := map[rootKey]bool{}
	for _, g := range guard {
		k := keyOf(g)
		if seen[k] {
			continue
		}
		seen[k] = true
		var err error
		if g.Span != nil {
			_, err = tx.ExecContext(ctx, "INSERT INTO correction_guard(correction_id,event_id,event_revision,part_index,utf8_start,utf8_end) VALUES(?,?,?,?,?,?)",
				corrID, g.Span.EventID, g.Span.Revision, g.Span.PartIndex, g.Span.Start, g.Span.End)
		} else {
			_, err = tx.ExecContext(ctx, "INSERT INTO correction_guard(correction_id,event_id,event_revision) VALUES(?,?,?)", corrID, g.Event.EventID, g.Event.Revision)
		}
		if err != nil {
			return zero, err
		}
	}
	for _, ref := range resulting {
		if _, err := tx.ExecContext(ctx, "INSERT INTO correction_resulting(correction_id,belief_id,revision) VALUES(?,?,?)", corrID, ref.ID, ref.Revision); err != nil {
			return zero, err
		}
	}
	dependents := map[string]bool{}
	for _, t := range cw.Targets {
		rows, err := tx.QueryContext(ctx, `SELECT p.belief_id FROM belief_premises p JOIN beliefs b ON b.id=p.belief_id AND b.current_revision=p.revision
 WHERE p.premise_kind='belief' AND p.premise_id=? AND p.premise_revision=?`, t.ID, t.Revision)
		if err != nil {
			return zero, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return zero, err
			}
			dependents[id] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return zero, err
		}
	}
	cr := model.CorrectionReceipt{Correction: corr.Ref(), Resulting: resulting, Invalidated: len(dependents)}
	if err := putReceipt(ctx, tx, auth.Principal, r.RequestID, digest, model.DigestReviseV1, "correction", cr); err != nil {
		return zero, err
	}
	if err := bumpWatermark(ctx, tx, "memory"); err != nil {
		return zero, err
	}
	if err := bumpWatermark(ctx, tx, "control"); err != nil {
		return zero, err
	}
	if err := audit(ctx, tx, auth.Principal, "belief.revise", corrID); err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, err
	}
	return cr, nil
}
