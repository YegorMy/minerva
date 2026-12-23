package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
)

func (s *Store) HeapStatus(ctx context.Context, auth model.Auth, space string) (model.HeapStatus, error) {
	result := model.HeapStatus{SpaceID: space, Status: "empty"}
	s.mu.Lock()
	defer s.mu.Unlock()
	if space == "" {
		return result, model.ErrInvalid
	}
	if err := s.readAuth(ctx, auth, space, ""); err != nil {
		return result, err
	}
	err := s.db.QueryRowContext(ctx, `SELECT g.id,g.input_vector,g.algorithm,g.label_version,g.corpus_wm,g.control_wm FROM heap_generations g
	 JOIN heap_active a ON a.generation=g.id WHERE a.space_id=?`, space).Scan(&result.Generation, &result.InputVector, &result.Algorithm, &result.LabelVersion, &result.CorpusWatermark, &result.ControlWatermark)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.Status = "ready"
	rows, err := s.db.QueryContext(ctx, "SELECT level,count(*) FROM heap_nodes WHERE generation=? GROUP BY level", result.Generation)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var level, count int
		if err := rows.Scan(&level, &count); err != nil {
			return result, err
		}
		result.Nodes[level-1] = count
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	rows.Close()
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE how='vector'),count(*) FILTER(WHERE how='attached'),count(*) FILTER(WHERE how='unassigned') FROM heap_members WHERE generation=?`, result.Generation).Scan(&result.Vector, &result.Attached, &result.Unassigned)
	return result, err
}
