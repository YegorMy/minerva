package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/policy"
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
		var cur int64
		var curDigest string
		err := c.QueryRowContext(ctx, "SELECT observed_seq,observed_manifest FROM extraction_progress WHERE space_id=? AND principal=? AND conversation_id=?", m.SpaceID, auth.Principal, m.ConversationID).Scan(&cur, &curDigest)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := c.ExecContext(ctx, "INSERT INTO extraction_progress(space_id,principal,conversation_id,observed_manifest,observed_seq,observed_windows_json,source_status) VALUES(?,?,?,?,?,?,'ok')",
				m.SpaceID, auth.Principal, m.ConversationID, digest, seq, string(wjson)); err != nil {
				return err
			}
		case err != nil:
			return err
		case seq < cur:
			return reasoned(model.ErrConflict, model.ReasonRequestConflict) // never roll an observation back
		case seq == cur:
			if curDigest != digest {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
		default:
			if _, err := c.ExecContext(ctx, "UPDATE extraction_progress SET observed_manifest=?,observed_seq=?,observed_windows_json=?,source_status='ok' WHERE space_id=? AND principal=? AND conversation_id=?",
				digest, seq, string(wjson), m.SpaceID, auth.Principal, m.ConversationID); err != nil {
				return err
			}
		}
		out, err = buildProgress(ctx, c, m.SpaceID, auth.Principal, m.ConversationID)
		return err
	})
	return out, err
}

// MarkSourceStatus records a source disposition. It only records: nothing here retires, empties
// or declares gone anything that was not confirmed.
func (s *Store) MarkSourceStatus(ctx context.Context, auth model.Auth, space, conversationID string, st model.ReadStatus, reason model.ReasonCode, observedSeq int64) error {
	if !validStatus(st) || conversationID == "" {
		return model.ErrInvalid
	}
	return s.txn(ctx, "source_status", func(c querier) error {
		if err := s.authorizeSpace(ctx, auth, space, true, conversationID); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, `INSERT INTO extraction_progress(space_id,principal,conversation_id,source_status) VALUES(?,?,?,?)
 ON CONFLICT(space_id,principal,conversation_id) DO UPDATE SET source_status=excluded.source_status`, space, auth.Principal, conversationID, string(st))
		return err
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
