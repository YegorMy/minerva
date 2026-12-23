package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type deletionEntry struct {
	ArtifactID string   `json:"artifact_id"`
	Artifacts  []string `json:"artifacts"`
	SpaceID    string   `json:"space_id"`
	Events     []string `json:"events"`
	Memories   []string `json:"memories"`
	Principal  string   `json:"principal"`
}

func (s *Store) DeleteArtifact(ctx context.Context, auth model.Auth, id string) (app.DeleteReceipt, error) {
	s.readerAccess.Lock()
	defer s.readerAccess.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := app.DeleteReceipt{ArtifactID: id, ExternalCopies: "not_managed", PhysicalPurge: "pending"}
	if err := s.ready(); err != nil {
		return r, err
	}
	// Destructive control-plane authority is not implied by ordinary scoped writes.
	if !auth.Owner || auth.Principal == "" {
		return r, model.ErrDenied
	}
	var space string
	err := s.db.QueryRowContext(ctx, "SELECT space_id FROM artifacts WHERE id=?", id).Scan(&space)
	if errors.Is(err, sql.ErrNoRows) {
		return r, model.ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if err := s.authorize(ctx, auth, space, policy.ArtifactDelete, id); err != nil {
		return r, err
	}
	entry := deletionEntry{ArtifactID: id, SpaceID: space, Principal: auth.Principal}
	rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT event_id FROM occurrences WHERE artifact_id=? LIMIT 100001", id)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var event string
		if err := rows.Scan(&event); err != nil {
			rows.Close()
			return r, err
		}
		entry.Events = append(entry.Events, event)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return r, err
	}
	if len(entry.Events) > 100000 {
		return r, fmt.Errorf("deletion exceeds prototype event budget")
	}
	rows, err = s.db.QueryContext(ctx, `SELECT DISTINCT artifact_id FROM occurrences WHERE event_id IN
 (SELECT event_id FROM occurrences WHERE artifact_id=?) ORDER BY artifact_id`, id)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var artifact string
		if err := rows.Scan(&artifact); err != nil {
			rows.Close()
			return r, err
		}
		entry.Artifacts = append(entry.Artifacts, artifact)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return r, err
	}
	if len(entry.Artifacts) == 0 {
		entry.Artifacts = []string{id}
	}
	// The entire dependency history is protected, not just currently cited refs.
	// Protection is inherited: beliefs resting (any revision) on a premise belief that is itself
	// affected are quarantined too.
	rows, err = s.db.QueryContext(ctx, `WITH RECURSIVE hit(id) AS (
 SELECT m.belief_id FROM belief_evidence m JOIN occurrences o ON o.event_id=m.event_id WHERE o.artifact_id=?
 UNION
 SELECT p.belief_id FROM belief_premises p JOIN hit ON p.premise_kind='belief' AND p.premise_id=hit.id
) SELECT id FROM hit ORDER BY id`, id)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var mem string
		if err := rows.Scan(&mem); err != nil {
			rows.Close()
			return r, err
		}
		entry.Memories = append(entry.Memories, mem)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return r, err
	}
	if s.ownerRAM != nil && s.ownerRAM.space == space {
		s.ownerRAM.invalidate(true)
	}
	// Journal first: replay after process failure must never revive denied content.
	if err := json.NewEncoder(s.journal).Encode(entry); err != nil {
		s.quarantined = true
		return r, err
	}
	if err := s.journal.Sync(); err != nil {
		s.quarantined = true
		return r, err
	}
	if err := s.applyDeletion(ctx, entry); err != nil {
		s.quarantined = true
		return r, err
	}
	r.Events = len(entry.Events)
	r.Memories = len(entry.Memories)
	r.ServingDenied = true
	if err := s.purgeDeleted(ctx); err == nil {
		r.PhysicalPurge = "managed_blob_files_removed; filesystem_remnants_not_guaranteed"
	}
	return r, nil
}

func (s *Store) applyDeletion(ctx context.Context, e deletionEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	artifacts := e.Artifacts
	if len(artifacts) == 0 {
		artifacts = []string{e.ArtifactID}
	}
	// control grows only when this application newly tombstones something, so replaying
	// an already-applied journal entry on Open does not move the watermark.
	changed := false
	for _, id := range artifacts {
		res, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO tombstones(kind,id,space_id) VALUES('artifact',?,?)", id, e.SpaceID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed = true
		}
		// Keep only the LF boundary. If the cursor was already damaged, the
		// negative sentinel still permits erasure and prevents unsafe replay.
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_jsonl_erased_prefix(space_id,provider,origin,input,end_offset)
 SELECT j.space_id,j.provider,j.origin,j.input,
 CASE WHEN json_valid(CAST(j.cursor AS TEXT)) THEN CASE WHEN json_type(CAST(j.cursor AS TEXT),'$.Prefix.End')='integer'
 AND json_extract(CAST(j.cursor AS TEXT),'$.Prefix.End')>0 THEN json_extract(CAST(j.cursor AS TEXT),'$.Prefix.End') ELSE -1 END ELSE -1 END
 FROM sync_jsonl_cursors j JOIN sync_jsonl_artifacts a USING(space_id,provider,origin,input) WHERE a.artifact_id=?
 ON CONFLICT(space_id,provider,origin,input) DO UPDATE SET end_offset=excluded.end_offset`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sync_jsonl_cursors WHERE (space_id,provider,origin,input) IN
 (SELECT space_id,provider,origin,input FROM sync_jsonl_artifacts WHERE artifact_id=?)`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE artifacts SET deleted=1 WHERE id=?", id); err != nil {
			return err
		}
	}
	// Other archived occurrences also contain the same denied event. Deny their
	// raw artifacts conservatively rather than leave a recoverable secret copy.
	taggedConversations := make(map[string]struct{})
	var conversation string
	foldedConversations := make(map[string]struct{})
	for _, id := range e.Events {
		res, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO tombstones(kind,id,space_id) VALUES('event',?,?)", id, e.SpaceID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed = true
		}
		if err := purgeIndexForEvent(ctx, tx, id); err != nil {
			return err
		}
		// Its marks go with its revisions; the segments of its conversation are folded again below.
		err = tx.QueryRowContext(ctx, `SELECT e.conversation_id FROM events e JOIN journal_area_marks m ON m.event_id=e.id WHERE e.id=? LIMIT 1`, id).Scan(&conversation)
		if err == nil {
			foldedConversations[conversation] = struct{}{}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE events SET deleted=1 WHERE id=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM event_fts WHERE event_id=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM occurrences WHERE event_id=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM event_revisions WHERE event_id=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_transitions SET source=json_remove(source,'$.quote','$.author')
			WHERE source_event_id=? AND source_event_id<>''`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_source_corrections SET previous_source=json_remove(previous_source,'$.quote','$.author')
			WHERE previous_source_event_id=? AND previous_source_event_id<>''`, id); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT e.conversation_id FROM events e WHERE e.id=? AND EXISTS (
			SELECT 1 FROM conversation_tags tag WHERE tag.space_id=? AND tag.conversation_id=e.conversation_id)`, id, e.SpaceID).Scan(&conversation)
		if err == nil {
			taggedConversations[conversation] = struct{}{}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	for conversation := range foldedConversations {
		if err := rebuildJournalAreas(ctx, tx, conversation); err != nil {
			return err
		}
	}
	for conversation := range taggedConversations {
		if err := pruneConversationTags(ctx, tx, e.SpaceID, conversation, e.Principal); err != nil {
			return err
		}
	}
	// Derived extraction bodies that depend on a deleted event are tombstoned in the same transaction.
	if err := tombstoneDerived(ctx, tx, e.Events); err != nil {
		return err
	}
	// Entries written by v4 name legacy memory IDs; those IDs are belief IDs after migration 005.
	beliefsChanged := false
	for _, id := range e.Memories {
		if err := purgeIndexForBelief(ctx, tx, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE beliefs SET quarantined=1 WHERE id=? AND quarantined=0", id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			beliefsChanged = true
		}
		if _, err := tx.ExecContext(ctx, "UPDATE belief_revisions SET body='{}' WHERE belief_id=? AND body<>'{}'", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_transitions SET reason='',source=json_remove(source,'$.quote') WHERE task_id=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_source_corrections SET previous_source=json_remove(previous_source,'$.quote') WHERE task_id=?", id); err != nil {
			return err
		}
	}
	// A correction whose target beliefs are affected (their transitive roots hit the deleted
	// events, so they are in e.Memories) loses its text too, even without anchors. Guard rows stay
	// in force.
	for _, id := range e.Memories {
		res, err := tx.ExecContext(ctx, `UPDATE corrections SET quarantined=1, body='{}' WHERE quarantined=0 AND id IN
 (SELECT correction_id FROM correction_targets WHERE belief_id=?)`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			beliefsChanged = true
		}
	}
	// A correction anchored on a denied event loses its text; its guard rows stay in force.
	for _, id := range e.Events {
		res, err := tx.ExecContext(ctx, `UPDATE corrections SET quarantined=1, body='{}' WHERE quarantined=0 AND id IN
 (SELECT correction_id FROM correction_guard WHERE event_id=?)`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			beliefsChanged = true
		}
	}
	if changed {
		if err := bumpWatermark(ctx, tx, "control"); err != nil {
			return err
		}
	}
	if beliefsChanged {
		if err := bumpWatermark(ctx, tx, "memory"); err != nil {
			return err
		}
	}
	if err := audit(ctx, tx, e.Principal, "artifact.delete", e.ArtifactID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) purgeDeleted(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT blob FROM artifacts WHERE deleted=1")
	if err != nil {
		return err
	}
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, ref)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if s.blobs != nil {
		for _, ref := range refs {
			if err := s.blobs.Remove(ref); err != nil {
				return err
			}
		}
	}
	_, err = s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}
