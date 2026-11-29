package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
	"aluna/minerva/storage"
)

var _ storage.EvidenceChanges = (*Store)(nil)

// First-use generations own a table of their own name. A republished copy gets
// a fresh pin, while index_documents and its FTS/vec table keep their slot ID.
func evidenceSlot(gen string) string {
	slot, _, _ := strings.Cut(gen, "~")
	return slot
}

func changeHead(ctx context.Context, q querier, space string) (int64, error) {
	var seq int64
	err := q.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM evidence_changes WHERE space_id=?", space).Scan(&seq)
	return seq, err
}

func (s *Store) BeginEvidenceDelta(ctx context.Context, auth model.Auth, req model.BuildRequest, projection, embedding, inputPolicy string) (model.GenerationManifest, int64, error) {
	var empty model.GenerationManifest
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, req.SpaceID, ""); err != nil {
		return empty, 0, err
	}
	if s.gate != nil || req.Kind != model.GenerationLexical && (req.Kind != model.GenerationVector || inputPolicy == "") {
		return empty, 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, 0, err
	}
	defer tx.Rollback()
	var previous, slot string
	var since int64
	err = tx.QueryRowContext(ctx, `SELECT g.id,c.slot,c.applied FROM generations g JOIN evidence_copies c ON c.generation_id=g.id
 WHERE g.space_id=? AND g.kind=? AND g.projection_profile_id=? AND g.embedding_profile_id=? AND g.embedding_input_policy=?
 AND c.applied>=0 AND (g.state='spare' OR (g.state='failed' AND g.id<>c.slot)) ORDER BY c.applied DESC LIMIT 1`,
		req.SpaceID, req.Kind, projection, embedding, inputPolicy).Scan(&previous, &slot, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, 0, nil
	}
	if err != nil {
		return empty, 0, err
	}
	var active string
	if err = tx.QueryRowContext(ctx, "SELECT generation_id FROM active_generations WHERE space_id=? AND kind=?", req.SpaceID, req.Kind).Scan(&active); err != nil {
		return empty, 0, err
	}
	if active != req.ExpectedActive {
		return empty, 0, model.ErrConflict
	}
	head, err := changeHead(ctx, tx, req.SpaceID)
	if err != nil {
		return empty, 0, err
	}
	corpus, control, err := readWatermarks(ctx, tx)
	if err != nil {
		return empty, 0, err
	}
	// Replaying the entire interval is safe after interruption, including when the
	// preceding attempt had already replaced some rows before failing.
	err = purgeIndexRows(ctx, tx, `SELECT p.doc_rowid FROM evidence_changes c
 CROSS JOIN index_document_spans p ON p.event_id=c.event_id JOIN index_documents d ON d.rowid=p.doc_rowid
 WHERE c.space_id=? AND c.seq>? AND d.generation_id=?`, req.SpaceID, since, slot)
	if err != nil {
		return empty, 0, err
	}
	id := slot + "~" + app.NewID("gen")
	if _, err = tx.ExecContext(ctx, `UPDATE generations SET id=?,state='building',corpus_wm=?,control_wm=?,documents=NULL,vectors=NULL,
 fail_reason='',manifest_sha256='',created_at=?,ready_at=NULL WHERE id=?`, id, corpus, control, time.Now().UTC().Format(time.RFC3339Nano), previous); err != nil {
		return empty, 0, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE evidence_copies SET generation_id=?,target=? WHERE slot=?", id, head, slot); err != nil {
		return empty, 0, err
	}
	m, err := loadGen(ctx, tx, req.SpaceID, id)
	if err != nil {
		return empty, 0, err
	}
	return m, since, tx.Commit()
}

func (s *Store) ScanChangedSources(ctx context.Context, auth model.Auth, space string, since int64, cur model.SourceCursor, lim model.ScanLimits) (model.SourceBatch, error) {
	return s.scanSources(ctx, auth, space, cur, lim, &since)
}

// Reproduce the public v2 digest in source order from already verified descriptors.
// No source bodies, lexical text or vectors are read or rewritten by this pass.
func (s *Store) WalkEvidenceDescriptors(ctx context.Context, auth model.Auth, space, gen string, visit func(model.IndexDocument) error) error {
	return s.readerSnapshot(ctx, func(q querier) error {
		if err := s.authorize(ctx, auth, space, policy.IndexRebuild, gen); err != nil {
			return err
		}
		m, err := loadGen(ctx, q, space, gen)
		if err != nil {
			return err
		}
		if s.gate != nil || m.State != model.GenerationBuilding || beliefIndexKind(m.Kind) {
			return model.ErrConflict
		}
		return walkEvidenceDescriptors(ctx, q, m, visit)
	})
}

func walkEvidenceDescriptors(ctx context.Context, q querier, m model.GenerationManifest, visit func(model.IndexDocument) error) error {
	rows, err := q.QueryContext(ctx, `SELECT d.id,d.source_sha256,d.lexical_sha256,p.event_id,p.revision,p.part_index,p.utf8_start,p.utf8_end
 FROM index_documents d JOIN index_document_spans p ON p.doc_rowid=d.rowid WHERE d.generation_id=?
 ORDER BY p.event_id,p.revision,p.part_index,p.utf8_start,p.utf8_end`, evidenceSlot(m.ID))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d model.IndexDocument
		var sp model.SpanRef
		if err := rows.Scan(&d.ID, &d.SourceSHA256, &d.LexicalSHA256, &sp.EventID, &sp.Revision, &sp.PartIndex, &sp.Start, &sp.End); err != nil {
			return err
		}
		d.SourceSpans = []model.SpanRef{sp}
		d.ProjectionProfileID = m.ProjectionProfileID
		if err := visit(d); err != nil {
			return err
		}
	}
	return rows.Err()
}
