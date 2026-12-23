package sqlite

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"

	"github.com/YegorMy/minerva/model"
)

// ActiveEvidenceBase reads the pointer and its freshness in one snapshot. A
// host gate can change access without advancing a database watermark, so its
// builds must always walk and authorize the source rows.
func (s *Store) ActiveEvidenceBase(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, bool, error) {
	defer s.lockPrimary(ctx)()
	var empty model.GenerationManifest
	if err := s.mutateAuth(ctx, auth, space, ""); err != nil {
		return empty, false, err
	}
	if kind != model.GenerationLexical && kind != model.GenerationVector {
		return empty, false, model.ErrInvalid
	}
	if s.gate != nil {
		return empty, false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, false, err
	}
	defer tx.Rollback()
	m, err := scanGen(tx.QueryRowContext(ctx, "SELECT "+genCols+" FROM generations WHERE space_id=? AND kind=? AND state='ready' AND id=(SELECT generation_id FROM active_generations WHERE space_id=? AND kind=?)", space, kind, space, kind))
	if errors.Is(err, model.ErrNotFound) {
		return empty, false, nil
	}
	if err != nil {
		return empty, false, err
	}
	corpus, control, err := readWatermarks(ctx, tx)
	if err != nil {
		return empty, false, err
	}
	var covered bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM evidence_copies WHERE generation_id=? AND applied=(SELECT coalesce(max(seq),0) FROM evidence_changes WHERE space_id=?))`, m.ID, space).Scan(&covered)
	return m, covered && m.CorpusWatermark == corpus && m.ControlWatermark == control, err
}

// Read active donor vectors under the same snapshot as the generation check.
// The partial index records only vector documents. Its rowid suffix picks the
// earliest donor deterministically even when many documents have the same text.
func (s *Store) EvidenceVectorsByInput(ctx context.Context, auth model.Auth, donor model.GenerationManifest, hashes []string) (map[string][]float32, error) {
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, donor.SpaceID, donor.ID); err != nil {
		return nil, err
	}
	if s.gate != nil || donor.ID == "" || donor.EmbeddingInputPolicy == "" {
		return nil, model.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var active int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM active_generations a JOIN generations g ON g.id=a.generation_id
 WHERE a.space_id=? AND a.kind='vector' AND g.space_id=a.space_id AND g.kind=a.kind AND g.state='ready' AND g.id=? AND g.embedding_profile_id=? AND g.embedding_input_policy=?`,
		donor.SpaceID, donor.ID, donor.EmbeddingProfileID, donor.EmbeddingInputPolicy).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrConflict
	}
	if err != nil {
		return nil, err
	}
	stmt, err := tx.PrepareContext(ctx, "SELECT embedding FROM "+vecTable(donor.ID)+` WHERE doc_rowid=(SELECT rowid FROM index_documents WHERE generation_id=? AND embedding_input_sha256=? ORDER BY rowid LIMIT 1)`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	found := make(map[string][]float32, len(hashes))
	for _, h := range hashes {
		if _, ok := found[h]; ok {
			continue
		}
		var raw []byte
		err := stmt.QueryRowContext(ctx, evidenceSlot(donor.ID), h).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(raw)%4 != 0 {
			return nil, model.ErrInvalid
		}
		v := make([]float32, len(raw)/4)
		for i := range v {
			v[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		}
		found[h] = v
	}
	return found, nil
}
