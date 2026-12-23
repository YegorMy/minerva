package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// Derived bodies (outputs, guards) are logical artifacts keyed by (sha, space, principal, source
// dependency-set digest): identical bytes from different source sets are independent copies.
// They are readable only through a root the caller owns, and only while EVERY recorded source
// event dependency is still live and readable by the caller (AND semantics). Deleting any one
// source event tombstones the body (applyDeletion calls tombstoneDerived); hashes and sizes stay.

const (
	artifactOutput      = "output"
	artifactGuard       = "guard"
	artifactWindowInput = "window_input" // P2.2a: the exact wire bytes of a captured window
	artifactMapping     = "mapping"      // P2.2b: the mapping body of one selected output
	artifactApplyPlan   = "apply_plan"   // P2.3a: the canonical plan of one apply, root kind "apply"
)

type srcEventInfo struct {
	Space   string
	Deleted bool
}

func srcEventState(ctx context.Context, c querier, id string) (srcEventInfo, error) {
	var e srcEventInfo
	var del int
	err := c.QueryRowContext(ctx, "SELECT c.space_id,e.deleted FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=?", id).Scan(&e.Space, &del)
	if errors.Is(err, sql.ErrNoRows) {
		return e, model.ErrNotFound
	}
	e.Deleted = del != 0
	return e, err
}

// guardClosure is the authoritative dependency closure of an epoch: the events of its guard.
func guardClosure(guardJSON string) ([]string, error) {
	var g model.JobGuard
	if err := json.Unmarshal([]byte(guardJSON), &g); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(g.Sources))
	for _, s := range g.Sources {
		ids = append(ids, s.EventID)
	}
	return sortedUnique(ids), nil
}

// resolveRoot checks that root names something owned by principal and returns its epoch.
func resolveRoot(ctx context.Context, c querier, root model.ArtifactRoot, principal string) (workKey string, epoch int64, err error) {
	switch root.Kind {
	case "apply":
		var owner string
		if e := c.QueryRowContext(ctx, "SELECT principal FROM extraction_applies WHERE apply_id=?", root.ID).Scan(&owner); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return "", 0, model.ErrNotFound
			}
			return "", 0, e
		}
		if owner != principal {
			return "", 0, model.ErrDenied
		}
		return "", 0, nil
	case "epoch":
		i := strings.LastIndexByte(root.ID, ':')
		if i < 0 {
			return "", 0, model.ErrInvalid
		}
		n, perr := strconv.ParseInt(root.ID[i+1:], 10, 64)
		if perr != nil || n < 1 {
			return "", 0, model.ErrInvalid
		}
		workKey, epoch = root.ID[:i], n
	case "attempt":
		a, aerr := loadAttempt(ctx, c, root.ID)
		if aerr != nil {
			return "", 0, aerr
		}
		workKey, epoch = a.WorkKey, a.Epoch
	default:
		return "", 0, model.ErrInvalid
	}
	w, err := loadWork(ctx, c, workKey)
	if err != nil {
		return "", 0, err
	}
	if w.Principal != principal {
		return "", 0, model.ErrDenied
	}
	if _, err := loadEpoch(ctx, c, workKey, epoch); err != nil {
		return "", 0, err
	}
	return workKey, epoch, nil
}

func normalizeDeps(b model.ArtifactBlob) (model.ArtifactBlob, []string, error) {
	ids := make([]string, 0, len(b.SourceDeps))
	for _, d := range b.SourceDeps {
		if d.Kind != "source_event" || d.ID == "" {
			return b, nil, model.ErrInvalid
		}
		ids = append(ids, d.ID)
	}
	ids = sortedUnique(ids)
	deps := make([]model.ArtifactRoot, len(ids))
	for i, id := range ids {
		deps[i] = model.ArtifactRoot{Kind: "source_event", ID: id}
	}
	b.SourceDeps = deps
	return b, ids, nil
}

func (s *Store) putArtifactTx(ctx context.Context, c querier, auth model.Auth, b model.ArtifactBlob, root model.ArtifactRoot) error {
	if !isHex64(b.SHA256) || shaHex(b.Body) != b.SHA256 || (b.Kind != artifactOutput && b.Kind != artifactGuard && b.Kind != artifactWindowInput && b.Kind != artifactMapping) || b.SpaceID == "" || b.Principal == "" {
		return model.ErrInvalid
	}
	if root.Kind != "epoch" && root.Kind != "attempt" {
		return model.ErrInvalid // manifest and apply roots belong to later slices
	}
	b, ids, err := normalizeDeps(b)
	if err != nil {
		return err
	}
	if b.Principal != auth.Principal {
		return model.ErrDenied
	}
	if err := s.authorizeSpace(ctx, auth, b.SpaceID, true, b.SHA256); err != nil {
		return err
	}
	wk, epoch, err := resolveRoot(ctx, c, root, b.Principal)
	if err != nil {
		return err
	}
	work, err := loadWork(ctx, c, wk)
	if err != nil {
		return err
	}
	if work.Space != b.SpaceID {
		return model.ErrDenied
	}
	ep, err := loadEpoch(ctx, c, wk, epoch)
	if err != nil {
		return err
	}
	if ep.GuardJSON == "" {
		return model.ErrConflict // no guard captured yet: the dependency closure is unknown
	}
	closure, err := guardClosure(ep.GuardJSON)
	if err != nil {
		return err
	}
	if strings.Join(closure, "\x00") != strings.Join(ids, "\x00") {
		return model.ErrConflict // a caller may not narrow (or widen) the authoritative closure
	}
	if err := s.checkDepEventsTx(ctx, c, auth, b.SpaceID, ids); err != nil {
		return err
	}
	return insertArtifactTx(ctx, c, b, root)
}

// checkDepEventsTx requires every dependency event to be readable by auth, in the space and live.
func (s *Store) checkDepEventsTx(ctx context.Context, c querier, auth model.Auth, space string, ids []string) error {
	for _, id := range ids {
		if err := s.authorize(ctx, auth, space, policy.SourceRead, id); err != nil {
			return err
		}
		st, err := srcEventState(ctx, c, id)
		if err != nil {
			return err
		}
		if st.Space != space {
			return model.ErrDenied
		}
		if st.Deleted {
			return model.ErrDeleted
		}
	}
	return nil
}

// insertArtifactTx stores the (already authorized and normalized) body and links it to its
// dependencies and root.
func insertArtifactTx(ctx context.Context, c querier, b model.ArtifactBlob, root model.ArtifactRoot) error {
	depsSHA := b.SourceDepsSHA256()
	var kind, state string
	var size int64
	err := c.QueryRowContext(ctx, "SELECT kind,state,size FROM extraction_artifacts WHERE sha256=? AND space_id=? AND principal=? AND source_deps_sha=?", b.SHA256, b.SpaceID, b.Principal, depsSHA).Scan(&kind, &state, &size)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := c.ExecContext(ctx, "INSERT INTO extraction_artifacts(sha256,space_id,principal,kind,source_deps_sha,body,size,state) VALUES(?,?,?,?,?,?,?,'live')",
			b.SHA256, b.SpaceID, b.Principal, b.Kind, depsSHA, b.Body, len(b.Body)); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if state != "live" {
			return model.ErrDeleted
		}
		if kind != b.Kind || size != int64(len(b.Body)) {
			return model.ErrConflict
		}
	}
	for _, d := range b.SourceDeps {
		if _, err := c.ExecContext(ctx, "INSERT OR IGNORE INTO extraction_artifact_roots(sha256,space_id,principal,source_deps_sha,root_kind,root_id) VALUES(?,?,?,?,?,?)", b.SHA256, b.SpaceID, b.Principal, depsSHA, d.Kind, d.ID); err != nil {
			return err
		}
	}
	_, err = c.ExecContext(ctx, "INSERT OR IGNORE INTO extraction_artifact_roots(sha256,space_id,principal,source_deps_sha,root_kind,root_id) VALUES(?,?,?,?,?,?)", b.SHA256, b.SpaceID, b.Principal, depsSHA, root.Kind, root.ID)
	return err
}

func (s *Store) PutArtifact(ctx context.Context, auth model.Auth, blob model.ArtifactBlob, root model.ArtifactRoot) error {
	return s.txn(ctx, "put_artifact", func(c querier) error { return s.putArtifactTx(ctx, c, auth, blob, root) })
}

func (s *Store) ReadArtifact(ctx context.Context, auth model.Auth, sha256 string, root model.ArtifactRoot) ([]byte, error) {
	var body []byte
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		body, err = s.readArtifactTx(ctx, c, auth, sha256, root)
		return err
	})
	if err != nil {
		return nil, err
	}
	return body, nil
}

// readArtifactTx is ReadArtifact inside the caller's transaction.
func (s *Store) readArtifactTx(ctx context.Context, c querier, auth model.Auth, sha256 string, root model.ArtifactRoot) ([]byte, error) {
	if root.Kind != "epoch" && root.Kind != "attempt" && root.Kind != "apply" {
		return nil, model.ErrDenied
	}
	var body []byte
	err := func() error {
		rows, err := c.QueryContext(ctx, `SELECT a.space_id,a.source_deps_sha,a.state,a.body FROM extraction_artifacts a
 WHERE a.sha256=? AND a.principal=? AND EXISTS(SELECT 1 FROM extraction_artifact_roots r WHERE r.sha256=a.sha256 AND r.space_id=a.space_id AND r.principal=a.principal AND r.source_deps_sha=a.source_deps_sha AND r.root_kind=? AND r.root_id=?)
 ORDER BY a.space_id,a.source_deps_sha`, sha256, auth.Principal, root.Kind, root.ID)
		if err != nil {
			return err
		}
		type cand struct {
			space, depsSHA, state string
			body                  []byte
		}
		var cands []cand
		for rows.Next() {
			var x cand
			var b []byte
			if err := rows.Scan(&x.space, &x.depsSHA, &x.state, &b); err != nil {
				rows.Close()
				return err
			}
			x.body = append([]byte(nil), b...)
			cands = append(cands, x)
		}
		rows.Close()
		var chosen *cand
		for i := range cands {
			if s.authorizeSpace(ctx, auth, cands[i].space, false, sha256) == nil {
				chosen = &cands[i]
				break
			}
		}
		if chosen == nil {
			return model.ErrDenied // unknown sha, unlinked root, other principal or space: indistinguishable
		}
		if _, _, err := resolveRoot(ctx, c, root, auth.Principal); err != nil {
			return model.ErrDenied
		}
		if chosen.state != "live" {
			return model.ErrDeleted
		}
		drows, err := c.QueryContext(ctx, "SELECT root_id FROM extraction_artifact_roots WHERE sha256=? AND space_id=? AND principal=? AND source_deps_sha=? AND root_kind='source_event' ORDER BY root_id", sha256, chosen.space, auth.Principal, chosen.depsSHA)
		if err != nil {
			return err
		}
		var deps []model.ArtifactRoot
		for drows.Next() {
			var id string
			if err := drows.Scan(&id); err != nil {
				drows.Close()
				return err
			}
			deps = append(deps, model.ArtifactRoot{Kind: "source_event", ID: id})
		}
		drows.Close()
		if (model.ArtifactBlob{SourceDeps: deps}).SourceDepsSHA256() != chosen.depsSHA {
			return model.ErrConflict // the stored closure is incomplete: refuse rather than serve a subset
		}
		for _, d := range deps {
			if err := s.authorize(ctx, auth, chosen.space, policy.SourceRead, d.ID); err != nil {
				return err
			}
			// the conversation gate guards every body that carries its text, not only the event gate
			var convID string
			if err := c.QueryRowContext(ctx, "SELECT conversation_id FROM events WHERE id=?", d.ID).Scan(&convID); err == nil {
				if err := s.authorize(ctx, auth, chosen.space, policy.SourceRead, convID); err != nil {
					return err
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			st, err := srcEventState(ctx, c, d.ID)
			if err != nil || st.Deleted {
				return model.ErrDeleted
			}
		}
		if chosen.body == nil {
			return model.ErrDeleted
		}
		body = chosen.body
		return nil
	}()
	if err != nil {
		return nil, err
	}
	return body, nil
}

// tombstoneDerived drops every derived body that depends on one of the deleted events. It runs
// inside the deletion transaction (live deletion and journal replay alike).
func tombstoneDerived(ctx context.Context, q querier, events []string) error {
	for _, id := range events {
		if _, err := q.ExecContext(ctx, `UPDATE extraction_artifacts SET body=NULL,state='tombstoned' WHERE state<>'tombstoned' AND EXISTS(
 SELECT 1 FROM extraction_artifact_roots r WHERE r.sha256=extraction_artifacts.sha256 AND r.space_id=extraction_artifacts.space_id AND r.principal=extraction_artifacts.principal AND r.source_deps_sha=extraction_artifacts.source_deps_sha AND r.root_kind='source_event' AND r.root_id=?)`, id); err != nil {
			return err
		}
	}
	return nil
}

// guardDepsSHA is the dependency-set digest of an epoch's guard: the second half of the logical
// identity of every artifact produced under that guard.
func guardDepsSHA(guardJSON string) (string, error) {
	ids, err := guardClosure(guardJSON)
	if err != nil {
		return "", err
	}
	b := model.ArtifactBlob{}
	for _, id := range ids {
		b.SourceDeps = append(b.SourceDeps, model.ArtifactRoot{Kind: "source_event", ID: id})
	}
	return b.SourceDepsSHA256(), nil
}
