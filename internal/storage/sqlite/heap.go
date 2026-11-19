package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"aluna/minerva/internal/app"
	"aluna/minerva/internal/heap"
	"aluna/minerva/model"
)

// BeginHeap freezes the candidate revisions and their session order before numerical work.
// The builder owns the corresponding vector input in memory or in its input file.
func (s *Store) BeginHeap(ctx context.Context, auth model.Auth, space, vectorGeneration, algorithm string) (string, error) {
	if space == "" || vectorGeneration == "" || algorithm == "" {
		return "", model.ErrInvalid
	}
	id := app.NewID("heap")
	err := s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `INSERT INTO heap_generations
		 SELECT ?,g.space_id,g.id,g.projection_profile_id,g.embedding_profile_id,?,g.corpus_wm,g.control_wm,
		 COALESCE((SELECT generation FROM heap_active WHERE space_id=g.space_id),''),'draft'
		 FROM generations g JOIN active_generations a ON a.generation_id=g.id AND a.space_id=g.space_id
		 WHERE g.space_id=? AND g.id=? AND a.kind='vector' AND g.kind='vector' AND g.state='ready'`, id, algorithm, space, vectorGeneration)
		if err := heapOne(r, err); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO heap_members(generation,event_id,revision,conversation_id,ordinal)
		 SELECT ?,e.id,e.current_revision,c.id,o.ordinal FROM conversations c JOIN events e ON e.conversation_id=c.id
		 JOIN session_event_order o ON o.event_id=e.id
		 WHERE c.space_id=? AND c.deleted=0 AND e.deleted=0
		 AND NOT EXISTS(SELECT 1 FROM tombstones WHERE kind='event' AND id=e.id)
		 AND NOT EXISTS(SELECT 1 FROM tombstones WHERE kind='conversation' AND id=c.id)`, id, space)
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) heapWrite(ctx context.Context, auth model.Auth, space, id string, fn func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.mutateAuth(ctx, auth, space, id); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func heapOne(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n != 1 {
		return model.ErrConflict
	}
	return err
}

// StageHeap takes Hierarchy's four levels and the exact same ordered vector
// references. A partially written draft can never become active.
func (s *Store) StageHeap(ctx context.Context, auth model.Auth, space, id string, levels [4]heap.Level, vectors []model.SourceRef) error {
	n := len(vectors)
	for _, l := range levels {
		if l.Count < 1 || l.Count > n || len(l.Membership) != n {
			return fmt.Errorf("invalid heap level size: %w", model.ErrInvalid)
		}
		seen := make([]bool, l.Count)
		for _, label := range l.Membership {
			if label < 0 || label >= l.Count {
				return model.ErrInvalid
			}
			seen[label] = true
		}
		for _, used := range seen {
			if !used {
				return model.ErrInvalid
			}
		}
		n = l.Count
	}
	err := s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
		if err := heapOne(tx.ExecContext(ctx, "UPDATE heap_generations SET state='writing' WHERE id=? AND space_id=? AND state='draft'", id, space)); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, "INSERT INTO heap_nodes(generation,level,node,parent_level,parent) VALUES(?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := len(levels) - 1; i >= 0; i-- {
			for node := range levels[i].Count {
				var pl, p any
				if i+1 < len(levels) {
					pl, p = i+2, levels[i+1].Membership[node]
				}
				if _, err := stmt.ExecContext(ctx, id, i+1, node, pl, p); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	const batch = 1000
	for start := 0; start < len(vectors); start += batch {
		err = s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx, "UPDATE heap_members SET leaf=?,how='vector' WHERE generation=? AND event_id=? AND revision=? AND how='unassigned'")
			if err != nil {
				return err
			}
			defer stmt.Close()
			for i := start; i < min(start+batch, len(vectors)); i++ {
				ref := vectors[i]
				if err := heapOne(stmt.ExecContext(ctx, levels[0].Membership[i], id, ref.EventID, ref.Revision)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
		return heapOne(tx.ExecContext(ctx, "UPDATE heap_generations SET state='staged' WHERE id=? AND space_id=? AND state='writing'", id, space))
	})
}
