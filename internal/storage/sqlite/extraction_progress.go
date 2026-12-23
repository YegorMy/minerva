package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// Observed/applied bookkeeping. In P2.1 nothing can install a window, so AppliedManifest is
// never advanced and every window stays a hole: selection or a later window's success cannot
// move it, and a denied or unavailable read is never reported as empty or gone.

func validStatus(st model.ReadStatus) bool {
	switch st {
	case model.ReadOK, model.ReadDenied, model.ReadGone, model.ReadTombstoned, model.ReadUnavailable:
		return true
	}
	return false
}

func (s *Store) RecordObserved(ctx context.Context, auth model.Auth, m model.SourceManifest, seq int64) (model.ConversationProgress, error) {
	if seq < 1 || m.Version != model.ManifestVersion || m.SpaceID == "" || m.ConversationID == "" {
		return model.ConversationProgress{}, model.ErrInvalid
	}
	digest := m.ComputeSourceDigest()
	if m.SourceDigest != "" && m.SourceDigest != digest {
		return model.ConversationProgress{}, model.ErrInvalid
	}
	if err := s.authorize(ctx, auth, m.SpaceID, policy.SourceRead, m.ConversationID); err != nil {
		return model.ConversationProgress{}, err
	}
	keys := make([]string, 0, len(m.Windows))
	for _, w := range m.Windows {
		keys = append(keys, string(w.Key))
	}
	wjson, _ := json.Marshal(keys)
	var out model.ConversationProgress
	err := s.txn(ctx, "observe", func(c querier) error {
		if err := s.authorizeSpace(ctx, auth, m.SpaceID, true, m.ConversationID); err != nil {
			return err
		}
		var cur, statusSeq int64
		var curDigest string
		err := c.QueryRowContext(ctx, "SELECT observed_seq,observed_manifest,status_seq FROM extraction_progress WHERE space_id=? AND principal=? AND conversation_id=?", m.SpaceID, auth.Principal, m.ConversationID).Scan(&cur, &curDigest, &statusSeq)
		known := true
		switch {
		case errors.Is(err, sql.ErrNoRows):
			known = false
		case err != nil:
			return err
		case seq < cur:
			return reasoned(model.ErrConflict, model.ReasonRequestConflict) // never roll an observation back
		case seq == cur && curDigest != digest:
			return reasoned(model.ErrConflict, model.ReasonRequestConflict)
		case seq < statusSeq:
			return stale(model.ReasonStaleObservation) // an older observation never overwrites a newer status
		case seq == cur:
			// exact replay: nothing to write
			if err := raiseSeqFloorTx(ctx, c, m.SpaceID, auth.Principal, seq); err != nil {
				return err
			}
			out, err = buildProgress(ctx, c, m.SpaceID, auth.Principal, m.ConversationID)
			return err
		}
		// The stored probe is the signal at read time; if the source moved since, the status is left
		// unknown so that the next scan reports the conversation as changed.
		pstatus, preason := "", ""
		if pr, exists, err := s.probeNowTx(ctx, c, auth, m.SpaceID, m.ConversationID); err != nil {
			return err
		} else if exists && pr.SHA == m.ProbeSHA256 {
			pstatus, preason = string(pr.Status), string(pr.Reason)
		}
		if !known {
			if _, err := c.ExecContext(ctx, `INSERT INTO extraction_progress(space_id,principal,conversation_id,observed_manifest,observed_seq,observed_windows_json,source_status,last_probe_sha,last_probe_status,last_probe_reason,status_seq)
 VALUES(?,?,?,?,?,?,'ok',?,?,?,?)`, m.SpaceID, auth.Principal, m.ConversationID, digest, seq, string(wjson), m.ProbeSHA256, pstatus, preason, seq); err != nil {
				return err
			}
		} else if _, err := c.ExecContext(ctx, `UPDATE extraction_progress SET observed_manifest=?,observed_seq=?,observed_windows_json=?,source_status='ok',last_probe_sha=?,last_probe_status=?,last_probe_reason=?,status_seq=?
 WHERE space_id=? AND principal=? AND conversation_id=?`, digest, seq, string(wjson), m.ProbeSHA256, pstatus, preason, seq, m.SpaceID, auth.Principal, m.ConversationID); err != nil {
			return err
		}
		if err := raiseSeqFloorTx(ctx, c, m.SpaceID, auth.Principal, seq); err != nil {
			return err
		}
		out, err = buildProgress(ctx, c, m.SpaceID, auth.Principal, m.ConversationID)
		return err
	})
	return out, err
}

// MarkSourceStatus records a source disposition as an ordered CAS on observedSeq: an observation
// older than the stored one is a no-op reported as a stale_observation StaleError. ok, denied, gone
// and tombstoned are re-verified against the source inside the transaction and refused with
// source_status_unproven when the source says otherwise; unavailable is an explicit uncertainty
// that needs no proof. Nothing here retires, empties or declares anything not confirmed.
func (s *Store) MarkSourceStatus(ctx context.Context, auth model.Auth, space, conversationID string, st model.ReadStatus, reason model.ReasonCode, observedSeq int64) error {
	if !validStatus(st) || conversationID == "" || observedSeq < 1 {
		return model.ErrInvalid
	}
	return s.txn(ctx, "source_status", func(c querier) error {
		if err := s.authorizeSpace(ctx, auth, space, true, conversationID); err != nil {
			return err
		}
		var cur int64
		err := c.QueryRowContext(ctx, "SELECT status_seq FROM extraction_progress WHERE space_id=? AND principal=? AND conversation_id=?", space, auth.Principal, conversationID).Scan(&cur)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && observedSeq < cur {
			return stale(model.ReasonStaleObservation)
		}
		if st != model.ReadUnavailable {
			r, err := s.readSourceTx(ctx, c, auth, space, conversationID)
			if err != nil {
				return err
			}
			if r.Status != st {
				return reasoned(model.ErrConflict, model.ReasonSourceUnproven)
			}
		}
		if st == model.ReadOK {
			// Only RecordObserved confirms a probe: a status-only ok has no recorded manifest to match,
			// so the stored probe is left alone and the next scan still reports what it finds.
			if _, err := c.ExecContext(ctx, `INSERT INTO extraction_progress(space_id,principal,conversation_id,source_status,status_seq) VALUES(?,?,?,?,?)
 ON CONFLICT(space_id,principal,conversation_id) DO UPDATE SET source_status=excluded.source_status,status_seq=excluded.status_seq`,
				space, auth.Principal, conversationID, string(st), observedSeq); err != nil {
				return err
			}
			return raiseSeqFloorTx(ctx, c, space, auth.Principal, observedSeq)
		}
		pr, _, err := s.probeNowTx(ctx, c, auth, space, conversationID)
		if err != nil {
			return err
		}
		psha, pstatus, preason := pr.SHA, pr.Status, pr.Reason
		if st == model.ReadDenied {
			// A denial may be partly off the active path (or transient on it): the fresh probe can stay
			// denied for a reason the recorded signal never covered. Always store the conservative
			// sentinel so the next successful observation, not a coarse status match, clears it.
			psha, pstatus, preason = "unobserved", model.ReadUnavailable, reason
		} else if st == model.ReadUnavailable && pr.Status != model.ReadUnavailable {
			// an uncertain read: the next successful probe of the very same bytes must be Changed
			pstatus, preason = model.ReadUnavailable, reason
		} else if st != model.ReadUnavailable && pr.Status != st {
			// the gate or source moved between the proof and this probe: the accepted status was never
			// observed with this signal, so it must not be acknowledged
			psha, pstatus, preason = "unobserved", model.ReadUnavailable, reason
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_progress(space_id,principal,conversation_id,source_status,last_probe_sha,last_probe_status,last_probe_reason,status_seq) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(space_id,principal,conversation_id) DO UPDATE SET source_status=excluded.source_status,last_probe_sha=excluded.last_probe_sha,
 last_probe_status=excluded.last_probe_status,last_probe_reason=excluded.last_probe_reason,status_seq=excluded.status_seq`,
			space, auth.Principal, conversationID, string(st), psha, string(pstatus), string(preason), observedSeq); err != nil {
			return err
		}
		return raiseSeqFloorTx(ctx, c, space, auth.Principal, observedSeq)
	})
}

func (s *Store) Progress(ctx context.Context, auth model.Auth, space, conversationID string) (model.ConversationProgress, error) {
	var out model.ConversationProgress
	err := s.snapshot(ctx, func(c querier) error {
		if err := s.authorizeSpace(ctx, auth, space, false, conversationID); err != nil {
			return err
		}
		var err error
		out, err = buildProgress(ctx, c, space, auth.Principal, conversationID)
		return err
	})
	return out, err
}

func buildProgress(ctx context.Context, c querier, space, principal, conv string) (model.ConversationProgress, error) {
	p := model.ConversationProgress{ConversationID: conv}
	var wjson, status string
	err := c.QueryRowContext(ctx, "SELECT observed_manifest,observed_seq,observed_windows_json,applied_manifest,source_status FROM extraction_progress WHERE space_id=? AND principal=? AND conversation_id=?", space, principal, conv).
		Scan(&p.ObservedManifest, &p.ObservedSeq, &wjson, &p.AppliedManifest, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return p, model.ErrNotFound
	}
	if err != nil {
		return p, err
	}
	p.SourceStatus = model.ReadStatus(status)
	var keys []string
	if err := json.Unmarshal([]byte(wjson), &keys); err != nil {
		return p, err
	}
	for _, k := range keys {
		rows, err := c.QueryContext(ctx, `SELECT w.work_key,w.current_epoch,w.state,w.reason,(SELECT count(*) FROM extraction_attempts a WHERE a.work_key=w.work_key)
 FROM extraction_work w WHERE w.principal=? AND w.space_id=? AND w.conversation_id=? AND w.window_key=? ORDER BY w.work_key`, principal, space, conv, k)
		if err != nil {
			return p, err
		}
		found := false
		for rows.Next() {
			wp := model.WindowProgress{WindowKey: model.WindowKey(k)}
			var state, reason string
			if err := rows.Scan(&wp.WorkKey, &wp.Epoch, &state, &reason, &wp.AttemptCount); err != nil {
				rows.Close()
				return p, err
			}
			wp.State, wp.Reason = model.WorkState(state), model.ReasonCode(reason)
			var inst string
			if e := c.QueryRowContext(ctx, "SELECT install FROM extraction_window_install WHERE work_key=? AND epoch=? AND complete=1", wp.WorkKey, wp.Epoch).Scan(&inst); e == nil {
				wp.Install = inst
			}
			p.Windows = append(p.Windows, wp)
			found = true
		}
		rows.Close()
		if !found {
			p.Windows = append(p.Windows, model.WindowProgress{WindowKey: model.WindowKey(k), State: model.WorkPending})
		}
	}
	return p, nil
}
