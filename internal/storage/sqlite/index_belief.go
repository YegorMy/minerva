package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func beliefIndexKind(k model.GenerationKind) bool {
	return k == model.GenerationBeliefLexical || k == model.GenerationBeliefVector
}

func lexicalIndexKind(k model.GenerationKind) bool {
	return k == model.GenerationLexical || k == model.GenerationBeliefLexical
}

func vectorIndexKind(k model.GenerationKind) bool {
	return k == model.GenerationVector || k == model.GenerationBeliefVector
}

// putBeliefDocument verifies canonical target, current head and complete inherited roots
// inside the write transaction. Roots supplied by the builder never grant access.
func (s *Store) putBeliefDocument(ctx context.Context, tx *sql.Tx, auth model.Auth, space string, m model.GenerationManifest, d model.IndexDocument) error {
	if d.ID == "" || d.ID != model.IndexDocumentID(d) || d.ProjectionProfileID != m.ProjectionProfileID {
		return fmt.Errorf("belief document identity mismatch: %w", model.ErrInvalid)
	}
	a, err := s.protectRef(ctx, tx, auth, *d.Memory, space)
	if err != nil {
		return err
	}
	if a.fresh == model.FreshnessUnverified {
		return fmt.Errorf("belief protection unverified: %w", model.ErrConflict)
	}
	if a.blocked() {
		return fmt.Errorf("belief unavailable for indexing: %w", model.ErrDeleted)
	}
	if a.head != d.Memory.Revision {
		return model.ErrConflict
	}
	c, err := beliefClosure(ctx, tx, d.Memory.ID)
	if err != nil {
		return err
	}
	if !c.Complete || c.Missing {
		return model.ErrConflict
	}
	if len(c.Roots) != len(d.Roots) {
		return fmt.Errorf("belief roots mismatch: %w", model.ErrConflict)
	}
	remaining := make(map[rootKey]bool, len(c.Roots))
	for _, r := range c.Roots {
		remaining[keyOf(r)] = true
	}
	for _, r := range d.Roots {
		k := keyOf(r)
		if !remaining[k] {
			return fmt.Errorf("belief roots mismatch: %w", model.ErrConflict)
		}
		delete(remaining, k)
	}
	var body []byte
	if err := tx.QueryRowContext(ctx, "SELECT body FROM belief_revisions WHERE belief_id=? AND revision=?", d.Memory.ID, d.Memory.Revision).Scan(&body); err != nil {
		return err
	}
	var b model.Belief
	if err := json.Unmarshal(body, &b); err != nil {
		return err
	}
	if b.ID != d.Memory.ID || b.Revision != d.Memory.Revision || b.SpaceID != space || d.SourceSHA256 != hexSHA(b.Statement) || d.LexicalSHA256 != hexSHA(d.LexicalText) {
		return fmt.Errorf("belief document digest mismatch: %w", model.ErrInvalid)
	}
	var rowid int64
	var text, lexicalSHA, sourceSHA string
	err = tx.QueryRowContext(ctx, "SELECT rowid,lexical_text,lexical_sha256,source_sha256 FROM index_documents WHERE generation_id=? AND id=?", m.ID, d.ID).Scan(&rowid, &text, &lexicalSHA, &sourceSHA)
	if err == nil {
		if text != d.LexicalText || lexicalSHA != d.LexicalSHA256 || sourceSHA != d.SourceSHA256 {
			return model.ErrConflict
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM index_document_memory WHERE doc_rowid=? AND belief_id=? AND revision=?", rowid, d.Memory.ID, d.Memory.Revision).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return model.ErrConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.ExecContext(ctx, "INSERT INTO index_documents(id,generation_id,projection_profile_id,lexical_text,lexical_sha256,source_sha256) VALUES(?,?,?,?,?,?)", d.ID, m.ID, d.ProjectionProfileID, d.LexicalText, d.LexicalSHA256, d.SourceSHA256)
	if err != nil {
		return err
	}
	rowid, err = res.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO index_document_memory(doc_rowid,belief_id,revision) VALUES(?,?,?)", rowid, d.Memory.ID, d.Memory.Revision); err != nil {
		return err
	}
	for i, r := range d.Roots {
		var part, start, end any
		if r.Span != nil {
			part, start, end = r.Span.PartIndex, r.Span.Start, r.Span.End
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO index_document_roots(doc_rowid,ord,event_id,event_revision,part_index,utf8_start,utf8_end) VALUES(?,?,?,?,?,?,?)", rowid, i, eventOf(r), revOf(r), part, start, end); err != nil {
			return err
		}
	}
	if lexicalIndexKind(m.Kind) {
		_, err = tx.ExecContext(ctx, "INSERT INTO "+ftsTable(m.ID)+"(rowid,lexical_text) VALUES(?,?)", rowid, d.LexicalText)
	}
	return err
}

// indexHits preserves raw ranks, but a belief target may only leave storage after R1.
// Freshness and requested status are assessed by Recall, not by index projections.
func (s *Store) indexHits(ctx context.Context, tx querier, auth model.Auth, space string, kind model.GenerationKind, ids []int64) ([]model.DocHit, error) {
	if !beliefIndexKind(kind) {
		return spansOf(ctx, tx, ids)
	}
	if err := s.authorize(ctx, auth, space, policy.MemoryHistory, ""); err != nil {
		return nil, err
	}
	hits := make([]model.DocHit, 0, len(ids))
	for i, id := range ids {
		r := model.MemoryRef{Kind: model.RefBelief}
		h := model.DocHit{Rank: i + 1}
		if err := tx.QueryRowContext(ctx, `SELECT d.id,m.belief_id,m.revision FROM index_documents d
 JOIN index_document_memory m ON m.doc_rowid=d.rowid WHERE d.rowid=?`, id).Scan(&h.DocID, &r.ID, &r.Revision); err != nil {
			return nil, err
		}
		a, err := s.protectRef(ctx, tx, auth, r, space)
		if errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrDeleted) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if a.blocked() {
			continue
		}
		h.Memory = &r
		hits = append(hits, h)
	}
	return hits, nil
}
