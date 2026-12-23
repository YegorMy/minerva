package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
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
	changedRows := ` FROM evidence_changes c
 CROSS JOIN index_document_spans p ON p.event_id=c.event_id JOIN index_documents d ON d.rowid=p.doc_rowid
 WHERE c.space_id=? AND c.seq>? AND d.generation_id=?`
	var removed []string
	if req.Kind == model.GenerationVector && s.ownerRAM != nil && s.ownerRAM.space == req.SpaceID {
		removed, err = scanValues[string](ctx, tx, "SELECT d.id"+changedRows, req.SpaceID, since, slot)
		if err != nil {
			return empty, 0, err
		}
	}
	err = purgeIndexRows(ctx, tx, "SELECT p.doc_rowid"+changedRows, req.SpaceID, since, slot)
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
	if err = tx.Commit(); err == nil {
		s.recordVectorChanges(req.SpaceID, slot, removed)
	}
	return m, since, err
}

func (s *Store) ScanChangedSources(ctx context.Context, auth model.Auth, space string, since int64, cur model.SourceCursor, lim model.ScanLimits) (model.SourceBatch, error) {
	return s.scanSources(ctx, auth, space, cur, lim, &since)
}

// The full and range walks read descriptor coordinates on a pinned WAL snapshot.
func (s *Store) descriptorGeneration(ctx context.Context, q querier, auth model.Auth, space, gen string) (model.GenerationManifest, error) {
	if err := s.authorize(ctx, auth, space, policy.IndexRebuild, gen); err != nil {
		return model.GenerationManifest{}, err
	}
	m, err := loadGen(ctx, q, space, gen)
	if err == nil && (s.gate != nil || beliefIndexKind(m.Kind)) {
		err = model.ErrConflict
	}
	return m, err
}

func (s *Store) WalkEvidenceDescriptors(ctx context.Context, auth model.Auth, space, gen string, visit func(model.IndexDocument) error) (map[int]model.ManifestBucket, error) {
	var saved map[int]model.ManifestBucket
	err := s.readerSnapshot(ctx, func(q querier) error {
		m, err := s.descriptorGeneration(ctx, q, auth, space, gen)
		if err != nil {
			return err
		}
		switch m.State {
		case model.GenerationReady:
			// A deletion may have purged active rows before the next publication.
			corpus, control, err := readWatermarks(ctx, q)
			if err != nil {
				return err
			}
			if corpus != m.CorpusWatermark || control != m.ControlWatermark {
				return model.ErrConflict
			}
		case model.GenerationBuilding:
		default:
			return model.ErrConflict
		}
		saved, err = readManifestBuckets(ctx, q, evidenceSlot(gen))
		if err != nil {
			return err
		}
		return walkEvidenceDescriptors(ctx, q, m, visit)
	})
	return saved, err
}

func readManifestBuckets(ctx context.Context, q querier, slot string) (map[int]model.ManifestBucket, error) {
	rows, err := q.QueryContext(ctx, "SELECT bucket,docs,sha256 FROM evidence_manifest_buckets WHERE slot=?", slot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	saved := make(map[int]model.ManifestBucket)
	for rows.Next() {
		var b model.ManifestBucket
		if err := rows.Scan(&b.Bucket, &b.Docs, &b.SHA256); err != nil {
			return nil, err
		}
		saved[b.Bucket] = b
	}
	return saved, rows.Err()
}

func (s *Store) WalkChangedEvidenceDescriptors(ctx context.Context, auth model.Auth, space, gen string, since int64, visit func(model.IndexDocument) error) (retained []model.ManifestBucket, dirty []int, err error) {
	err = s.readerSnapshot(ctx, func(q querier) error {
		m, err := s.descriptorGeneration(ctx, q, auth, space, gen)
		if err != nil {
			return err
		}
		if m.State != model.GenerationBuilding {
			return model.ErrConflict
		}
		saved, err := readManifestBuckets(ctx, q, evidenceSlot(gen))
		if err != nil {
			return err
		}
		if len(saved) == 0 {
			tctx, timing := ownertrace.StartPoll(ctx, "descriptors", string(m.Kind))
			var count int64
			err := walkEvidenceDescriptors(tctx, q, m, func(d model.IndexDocument) error {
				count++
				return visit(d)
			})
			timing.PollDone(count, err)
			return err
		}
		events, err := q.QueryContext(ctx, "SELECT event_id FROM evidence_changes WHERE space_id=? AND seq>?", space, since)
		if err != nil {
			return err
		}
		defer events.Close()
		changed := map[int]bool{}
		for events.Next() {
			var event string
			if err := events.Scan(&event); err != nil {
				return err
			}
			changed[model.ManifestBucketFor(event)] = true
		}
		if err := events.Err(); err != nil {
			return err
		}
		for _, b := range saved {
			if !changed[b.Bucket] {
				retained = append(retained, b)
			}
		}
		dirty = slices.Sorted(maps.Keys(changed))
		for _, i := range dirty {
			lower, upper := model.ManifestBucketBounds(i)
			if err := walkDescriptorRange(ctx, q, m, lower, upper, visit); err != nil {
				return err
			}
		}
		return nil
	})
	return retained, dirty, err
}

func walkEvidenceDescriptors(ctx context.Context, q querier, m model.GenerationManifest, visit func(model.IndexDocument) error) error {
	return walkDescriptorRange(ctx, q, m, "", "", visit)
}

func walkDescriptorRange(ctx context.Context, q querier, m model.GenerationManifest, lower, upper string, visit func(model.IndexDocument) error) error {
	query := `SELECT d.id,d.source_sha256,d.lexical_sha256,p.event_id,p.revision,p.part_index,p.utf8_start,p.utf8_end
 FROM evidence_coordinates p CROSS JOIN index_documents d ON d.rowid=p.doc_rowid WHERE p.slot=?`
	args := []any{evidenceSlot(m.ID)}
	if lower != "" {
		query += " AND p.event_id>=?"
		args = append(args, lower)
	}
	if upper != "" {
		query += " AND p.event_id<?"
		args = append(args, upper)
	}
	rows, err := q.QueryContext(ctx, query+" ORDER BY p.event_id,p.revision,p.part_index,p.utf8_start,p.utf8_end", args...)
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
