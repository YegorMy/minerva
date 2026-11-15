package sqlite

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"aluna/minerva/model"
)

const maxQueryK = 10000

// queryGen resolves a ready generation of the wanted kind in space.
func (s *Store) queryGen(ctx context.Context, q querier, space, gen string, kind model.GenerationKind) (model.GenerationManifest, error) {
	m, err := loadGen(ctx, q, space, gen)
	if err != nil {
		return m, err
	}
	if m.State != model.GenerationReady && m.State != model.GenerationRetired {
		return m, fmt.Errorf("generation is not ready: %w", model.ErrConflict)
	}
	if !(lexicalIndexKind(kind) && lexicalIndexKind(m.Kind) || vectorIndexKind(kind) && vectorIndexKind(m.Kind)) {
		return m, fmt.Errorf("generation kind mismatch: %w", model.ErrConflict)
	}
	return m, nil
}

// spansOf maps doc rowids to (doc id, spans) in the order given.
func spansOf(ctx context.Context, q querier, rowids []int64) ([]model.DocHit, error) {
	hits := make([]model.DocHit, 0, len(rowids))
	for i, r := range rowids {
		h := model.DocHit{Rank: i + 1, Spans: []model.SpanRef{}}
		if err := q.QueryRowContext(ctx, "SELECT id FROM index_documents WHERE rowid=?", r).Scan(&h.DocID); err != nil {
			return nil, err
		}
		rows, err := q.QueryContext(ctx, "SELECT event_id,revision,part_index,utf8_start,utf8_end FROM index_document_spans WHERE doc_rowid=? ORDER BY rowid", r)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sp model.SpanRef
			if err := rows.Scan(&sp.EventID, &sp.Revision, &sp.PartIndex, &sp.Start, &sp.End); err != nil {
				rows.Close()
				return nil, err
			}
			h.Spans = append(h.Spans, sp)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, nil
}

func (s *Store) QueryLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int) (model.QueryPage, error) {
	var page model.QueryPage
	if k <= 0 || k > maxQueryK {
		return page, fmt.Errorf("k out of range: %w", model.ErrInvalid)
	}
	words := strings.Fields(query)
	if len(words) == 0 || len(query) > 4096 || len(words) > 64 {
		return page, fmt.Errorf("empty or oversized query: %w", model.ErrInvalid)
	}
	for i, w := range words {
		words[i] = "\"" + strings.ReplaceAll(w, "\"", "\"\"") + "\""
	}
	match := strings.Join(words, " OR ")
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.readAuth(ctx, auth, space, gen); err != nil {
		return page, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	m, err := s.queryGen(ctx, tx, space, gen, model.GenerationLexical)
	if err != nil {
		return page, err
	}
	// Each generation has its own FTS table: scope and BM25 statistics are the generation's alone.
	rows, err := tx.QueryContext(ctx, "SELECT rowid FROM "+ftsTable(gen)+" WHERE "+ftsTable(gen)+" MATCH ? ORDER BY rank, rowid LIMIT ?", match, k)
	if err != nil {
		return page, err
	}
	var ids []int64
	for rows.Next() {
		var r int64
		if err := rows.Scan(&r); err != nil {
			rows.Close()
			return page, err
		}
		ids = append(ids, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return page, err
	}
	page.Hits, err = s.indexHits(ctx, tx, auth, space, m.Kind, ids)
	if err != nil {
		return page, err
	}
	page.Examined = len(ids)
	page.Exhausted = len(ids) < k
	return page, nil
}

func (s *Store) QueryVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int) (model.QueryPage, error) {
	return s.queryVectors(ctx, auth, space, gen, vec, k, nil)
}

func (s *Store) QueryScopedVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int, scope model.SourceScope) (model.QueryPage, error) {
	if err := scope.Validate(); err != nil || !scope.HasAnchor() {
		return model.QueryPage{}, model.ErrInvalid
	}
	return s.queryVectors(ctx, auth, space, gen, vec, k, &scope)
}

func (s *Store) queryVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int, scope *model.SourceScope) (model.QueryPage, error) {
	var page model.QueryPage
	if k <= 0 || k > maxQueryK {
		return page, fmt.Errorf("k out of range: %w", model.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.readAuth(ctx, auth, space, gen); err != nil {
		return page, err
	}
	var conversations []string
	if scope != nil {
		var err error
		conversations, err = s.sourceScope(ctx, auth, space, *scope)
		if err != nil {
			return page, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	m, err := s.queryGen(ctx, tx, space, gen, model.GenerationVector)
	if err != nil {
		return page, err
	}
	var ep model.EmbeddingProfile
	if err := loadProfile(ctx, tx, "embedding_profiles", m.EmbeddingProfileID, &ep); err != nil {
		return page, err
	}
	if err := checkVector(ep, vec); err != nil {
		return page, err
	}
	var ids []int64
	if scope != nil {
		if m.Kind != model.GenerationVector || ep.Metric != "cosine" {
			return page, fmt.Errorf("scope requires source cosine generation: %w", model.ErrInvalid)
		}
		ids, err = s.scopedVectorIDs(ctx, tx, space, m, ep, vec, k, *scope, conversations)
	} else if s.vectorRAM != nil && ep.Metric == "cosine" {
		ids, err = s.ramVectorIDs(ctx, tx, space, m, ep, vec, k)
	} else {
		ids, err = sqlVectorIDs(ctx, tx, gen, vec, k)
	}
	if err != nil {
		return page, err
	}
	page.Hits, err = s.indexHits(ctx, tx, auth, space, m.Kind, ids)
	if err != nil {
		return page, err
	}
	page.Examined = len(ids)
	page.Exhausted = len(ids) < k
	return page, nil
}

func sqlVectorIDs(ctx context.Context, tx querier, gen string, vec []float32, k int) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT doc_rowid,distance FROM "+vecTable(gen)+" WHERE embedding MATCH ? AND k=? ORDER BY distance", encodeVec(vec), k)
	if err != nil {
		return nil, err
	}
	// vec0 allows only a single ORDER BY distance, so the (distance, doc rowid) tie-break is applied
	// here, after vec0 has chosen its k rows. Known limitation: ties at the k boundary are cut by
	// vec0 before this tie-break, so which tied document survives is not guaranteed.
	var found []vectorNeighbor
	for rows.Next() {
		var r vectorNeighbor
		if err := rows.Scan(&r.id, &r.dist); err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	sort.SliceStable(found, func(i, j int) bool {
		return nearerVector(found[i], found[j])
	})
	ids := make([]int64, len(found))
	for i, f := range found {
		ids[i] = f.id
	}
	return ids, nil
}
