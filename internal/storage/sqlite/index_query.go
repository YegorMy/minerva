package sqlite

import (
	"context"
	"fmt"
	"strings"

	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

const maxQueryK = 10000

const spanOrder = "p.event_id,p.revision,p.part_index,p.utf8_start,p.utf8_end"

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
	return s.queryLexical(ctx, auth, space, gen, query, k, nil, nil)
}

func (s *Store) QueryScopedLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int, scope model.SourceScope) (model.QueryPage, error) {
	if err := scope.Validate(); err != nil || !scope.HasAnchor() {
		return model.QueryPage{}, model.ErrInvalid
	}
	return s.queryLexical(ctx, auth, space, gen, query, k, &scope, nil)
}

// auto, when set, restricts by the area selection instead of scope; the two are never both set.
func (s *Store) queryLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int, scope *model.SourceScope, auto *storage.AutoSelection) (model.QueryPage, error) {
	var page model.QueryPage
	if k <= 0 || k > maxQueryK {
		return page, fmt.Errorf("k out of range: %w", model.ErrInvalid)
	}
	words := strings.Fields(query)
	if len(words) == 0 || len(query) > storage.MaxLexicalQueryBytes || len(words) > storage.MaxLexicalQueryTerms {
		return page, fmt.Errorf("empty or oversized query: %w", model.ErrInvalid)
	}
	for i, w := range words {
		words[i] = "\"" + strings.ReplaceAll(w, "\"", "\"\"") + "\""
	}
	match := strings.Join(words, " OR ")
	err := s.poolSnapshot(ctx, "lexical", func(tx querier, _ bool) error {
		if err := s.readAuth(ctx, auth, space, gen); err != nil {
			return err
		}
		filter := ""
		args := []any{match}
		if scope != nil {
			conversations, err := s.sourceScope(ctx, tx, auth, space, *scope)
			if err != nil {
				return err
			}
			scoped, values := scopedDocuments("p.doc_rowid", space, gen, *scope, conversations)
			// Unary + keeps the scope list a plain filter: without it SQLite pushes it into
			// FTS5 and re-runs MATCH once per scoped rowid (seconds on large indexes).
			filter = " AND +f.rowid IN (" + scoped + ")"
			args = append(args, values...)
		}
		if auto != nil {
			selected, values := autoDocuments(space, gen, auto)
			filter = " AND +f.rowid IN (" + selected + ")"
			args = append(args, values...)
		}
		m, err := s.queryGen(ctx, tx, space, gen, model.GenerationLexical)
		if err != nil {
			return err
		}
		// Each generation has its own FTS table: scope and BM25 statistics are the generation's alone.
		if (scope != nil || auto != nil) && m.Kind != model.GenerationLexical {
			return model.ErrInvalid
		}
		table := ftsTable(gen)
		querySQL := "SELECT f.rowid FROM " + table + " f WHERE " + table + " MATCH ?" + filter + " ORDER BY f.rank,f.rowid LIMIT ?"
		if evidenceSlot(gen) != gen {
			// A full build inserts chunks in canonical span order. Delta inserts arrive
			// later, so physical rowid no longer reproduces its equal-rank ordering.
			querySQL = "SELECT f.rowid FROM " + table + " f JOIN index_document_spans p ON p.doc_rowid=f.rowid WHERE " + table + " MATCH ?" + filter + " ORDER BY f.rank," + spanOrder + " LIMIT ?"
		}
		rows, err := tx.QueryContext(ctx, querySQL, append(args, k)...)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var r int64
			if err := rows.Scan(&r); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		page.Hits, err = s.indexHits(ctx, tx, auth, space, m.Kind, ids)
		if err != nil {
			return err
		}
		page.Examined = len(ids)
		page.Exhausted = len(ids) < k
		return nil
	})
	return page, err
}

func (s *Store) QueryVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int) (model.QueryPage, error) {
	return s.queryVectors(ctx, auth, space, gen, vec, k, nil, nil)
}

func (s *Store) QueryScopedVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int, scope model.SourceScope) (model.QueryPage, error) {
	if err := scope.Validate(); err != nil || !scope.HasAnchor() {
		return model.QueryPage{}, model.ErrInvalid
	}
	return s.queryVectors(ctx, auth, space, gen, vec, k, &scope, nil)
}

func (s *Store) queryVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int, scope *model.SourceScope, auto *storage.AutoSelection) (model.QueryPage, error) {
	var page model.QueryPage
	if k <= 0 || k > maxQueryK {
		return page, fmt.Errorf("k out of range: %w", model.ErrInvalid)
	}
	// One scan-pool snapshot covers scope, generation, profile, neighbors and hits.
	// Without a pool (standalone reader) it runs under s.mu on the primary connection.
	err := s.poolSnapshot(ctx, "dense", func(tx querier, pooled bool) error {
		if err := s.readAuth(ctx, auth, space, gen); err != nil {
			return err
		}
		var conversations []string
		if scope != nil {
			var err error
			conversations, err = s.sourceScope(ctx, tx, auth, space, *scope)
			if err != nil {
				return err
			}
		}
		m, err := s.queryGen(ctx, tx, space, gen, model.GenerationVector)
		if err != nil {
			return err
		}
		var ep model.EmbeddingProfile
		if err := loadProfile(ctx, tx, "embedding_profiles", m.EmbeddingProfileID, &ep); err != nil {
			return err
		}
		if err := checkVector(ep, vec); err != nil {
			return err
		}
		// Like scope, an automatic selection speaks about source documents of a cosine generation.
		if auto != nil && (m.Kind != model.GenerationVector || ep.Metric != "cosine") {
			return fmt.Errorf("auto selection requires a source cosine generation: %w", model.ErrInvalid)
		}
		var ids []int64
		usedRAM := false
		if pooled {
			ids, usedRAM, err = s.ownerNeighbors(ctx, tx, space, gen, ep.ID, vec, k, scope, conversations, auto)
		}
		source := "sql"
		if usedRAM {
			source = "ram"
		}
		ownertrace.From(ctx).DenseSource(source)
		if !usedRAM {
			if auto != nil {
				selected, values := autoDocuments(space, gen, auto)
				ids, err = sqlVectorIDs(ctx, tx, gen, vec, k, " AND doc_rowid IN ("+selected+")", values)
			} else if scope != nil {
				if m.Kind != model.GenerationVector || ep.Metric != "cosine" {
					return fmt.Errorf("scope requires source cosine generation: %w", model.ErrInvalid)
				}
				ids, err = s.scopedVectorIDs(ctx, tx, space, m, ep, vec, k, *scope, conversations)
			} else if s.vectorRAM != nil && ep.Metric == "cosine" {
				ids, err = s.ramVectorIDs(ctx, tx, space, m, ep, vec, k)
			} else {
				ids, err = sqlVectorIDs(ctx, tx, gen, vec, k, "", nil)
			}
		}
		if err != nil {
			return err
		}
		page.Hits, err = s.indexHits(ctx, tx, auth, space, m.Kind, ids)
		if err != nil {
			return err
		}
		page.Examined = len(ids)
		page.Exhausted = len(ids) < k
		return nil
	})
	if err != nil {
		return model.QueryPage{}, err
	}
	return page, nil
}

// restrict, with its args, is added to the KNN constraints so vec0 picks k among the admitted rows.
func sqlVectorIDs(ctx context.Context, tx querier, gen string, vec []float32, k int, restrict string, restrictArgs []any) ([]int64, error) {
	// vec0 selects the k rows before the outer sort. Its pre-existing cutoff
	// ambiguity for equal distances remains; order selected ties as in a full build.
	from := "neighbors n"
	order := "n.distance,n.doc_rowid"
	if evidenceSlot(gen) != gen {
		from += " JOIN index_document_spans p ON p.doc_rowid=n.doc_rowid"
		order = "n.distance," + spanOrder
	}
	rows, err := tx.QueryContext(ctx, "WITH neighbors AS MATERIALIZED (SELECT doc_rowid,distance FROM "+vecTable(gen)+" WHERE embedding MATCH ? AND k=?"+restrict+" ORDER BY distance) SELECT n.doc_rowid FROM "+from+" ORDER BY "+order, append([]any{encodeVec(vec), k}, restrictArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
