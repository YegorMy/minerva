package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/heap"
	"github.com/YegorMy/minerva/model"
)

// BeginHeap freezes the candidate revisions and their session order before numerical work.
// The builder owns the corresponding vector input in memory or in its input file.
func (s *Store) BeginHeap(ctx context.Context, auth model.Auth, space, vectorGeneration, algorithm string) (string, error) {
	if vectorGeneration == "" {
		return "", model.ErrInvalid
	}
	return s.beginHeap(ctx, auth, space, vectorGeneration, algorithm, nil)
}

func (s *Store) beginHeap(ctx context.Context, auth model.Auth, space, vectorGeneration, algorithm string, export func(*sql.Tx, string) error) (string, error) {
	if space == "" || algorithm == "" {
		return "", model.ErrInvalid
	}
	// The separate WAL reader keeps one source snapshot while the writer yields
	// between pages. ReadStore opens mode=ro and does not acquire another flock.
	reader, err := openReadOnly(ctx, s.root, s.blobs, false)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	snapshot, err := reader.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer snapshot.Rollback()
	id := app.NewID("heap")
	err = s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
		// Store.mu serializes this read boundary with imports and evidence publication.
		corpus, control, err := readWatermarks(ctx, snapshot)
		if err != nil {
			return err
		}
		if vectorGeneration == "" {
			err = snapshot.QueryRowContext(ctx, "SELECT generation_id FROM active_generations WHERE space_id=? AND kind='vector'", space).Scan(&vectorGeneration)
			if errors.Is(err, sql.ErrNoRows) {
				return model.ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		r, err := tx.ExecContext(ctx, `INSERT INTO heap_generations(id,space_id,input_vector,projection,embedding,algorithm,corpus_wm,control_wm,expected_active,state)
		 SELECT ?,g.space_id,g.id,g.projection_profile_id,g.embedding_profile_id,?,?,?,
		 COALESCE((SELECT generation FROM heap_active WHERE space_id=g.space_id),''),'draft'
		 FROM generations g JOIN active_generations a ON a.generation_id=g.id AND a.space_id=g.space_id
		 WHERE g.space_id=? AND g.id=? AND a.kind='vector' AND g.kind='vector' AND g.state='ready'`, id, algorithm, corpus, control, space, vectorGeneration)
		return heapOne(r, err)
	})
	if err != nil {
		return "", err
	}
	// Insert in both primary-key and cursor order. Random positions would
	// repeatedly dirty the same index pages while the source pins the WAL.
	const pageSize = 4096
	var last string
	for first := int64(1); ; first += pageSize {
		var page, next string
		err = snapshot.QueryRowContext(ctx, `SELECT json_group_array(json_array(id,current_revision,conversation_id,ordinal)),coalesce(max(id),'')
		 FROM (SELECT e.id,e.current_revision,e.conversation_id,o.ordinal FROM events e
		 CROSS JOIN conversations c ON c.id=e.conversation_id CROSS JOIN session_event_order o ON o.event_id=e.id
		 WHERE e.id>? AND c.space_id=? AND c.deleted=0 AND e.deleted=0
		 AND NOT EXISTS(SELECT 1 FROM tombstones WHERE kind='event' AND id=e.id)
		 AND NOT EXISTS(SELECT 1 FROM tombstones WHERE kind='conversation' AND id=c.id)
		 ORDER BY e.id LIMIT ?)`, last, space, pageSize).Scan(&page, &next)
		if err != nil {
			return "", err
		}
		if next == "" {
			break
		}
		last = next
		err = s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO heap_members(generation,event_id,revision,conversation_id,ordinal,position)
			 SELECT ?,value->>0,value->>1,value->>2,value->>3,?+key FROM json_each(?)`, id, first, page)
			return err
		})
		if err != nil {
			return "", err
		}
	}
	if export != nil {
		if err := export(snapshot, vectorGeneration); err != nil {
			return "", err
		}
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

// HeapStageReceipt counts exact references from the builder's frozen input.
type HeapStageReceipt struct{ Vectors, Short, Skipped int }

// StageHeap takes Hierarchy's four levels and the same ordered vector references.
// short lists the input messages below the numerical letter threshold.
func (s *Store) StageHeap(ctx context.Context, auth model.Auth, space, id string, levels [4]heap.Level, vectors, short []model.SourceRef) (HeapStageReceipt, error) {
	var receipt HeapStageReceipt
	n := len(vectors)
	for _, l := range levels {
		if l.Count < 0 || l.Count > n || len(l.Membership) != n || n > 0 && l.Count == 0 {
			return receipt, fmt.Errorf("invalid heap level size: %w", model.ErrInvalid)
		}
		seen := make([]bool, l.Count)
		for _, label := range l.Membership {
			if label < 0 || label >= l.Count {
				return receipt, model.ErrInvalid
			}
			seen[label] = true
		}
		for _, used := range seen {
			if !used {
				return receipt, model.ErrInvalid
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
		return receipt, err
	}
	const batch = 1000
	seen := make(map[model.SourceRef]struct{}, len(vectors)+len(short))
	for start := 0; start < len(vectors)+len(short); start += batch {
		err = s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx, `UPDATE heap_members SET leaf=?1,how=CASE WHEN ?1 IS NULL THEN 'unassigned' ELSE 'vector' END,
			 short_parent=CASE WHEN ?1 IS NULL THEN COALESCE((SELECT json_extract(body,'$.parent_id') FROM event_revisions
			 WHERE event_id=?3 AND revision=?4),'') END WHERE generation=?2 AND event_id=?3 AND revision=?4`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for i := start; i < min(start+batch, len(vectors)+len(short)); i++ {
				var ref model.SourceRef
				var leaf any
				if i < len(vectors) {
					ref = vectors[i]
					leaf = levels[0].Membership[i]
				} else {
					ref = short[i-len(vectors)]
				}
				if _, dup := seen[ref]; dup {
					return fmt.Errorf("duplicate heap input reference: %w", model.ErrInvalid)
				}
				seen[ref] = struct{}{}
				r, err := stmt.ExecContext(ctx, leaf, id, ref.EventID, ref.Revision)
				if err != nil {
					return err
				}
				n, err := r.RowsAffected()
				if err != nil {
					return err
				}
				if n == 0 {
					var foreign bool
					err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=? AND c.space_id<>?)`, ref.EventID, space).Scan(&foreign)
					if err != nil {
						return err
					}
					if foreign {
						return model.ErrDenied
					}
					receipt.Skipped++
				} else if leaf == nil {
					receipt.Short++
				} else {
					receipt.Vectors++
				}
			}
			return nil
		})
		if err != nil {
			return HeapStageReceipt{}, err
		}
	}
	// Attach in bounded writes so labels can read the complete draft before publication.
	for start := 0; start < len(short); start += batch {
		var ids []string
		for _, ref := range short[start:min(start+batch, len(short))] {
			ids = append(ids, ref.EventID)
		}
		keys, err := json.Marshal(ids)
		if err != nil {
			return HeapStageReceipt{}, err
		}
		err = s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `WITH links AS MATERIALIZED (
		 SELECT m.event_id,coalesce(
		  (SELECT p.leaf FROM heap_current_members p WHERE p.generation=m.generation AND p.event_id=m.short_parent AND p.conversation_id=m.conversation_id AND p.how='vector'),
		  (SELECT v.leaf FROM heap_current_members v WHERE v.generation=m.generation AND v.conversation_id=m.conversation_id AND v.how='vector'
		   AND (v.ordinal,v.event_id)<(m.ordinal,m.event_id) ORDER BY v.ordinal DESC,v.event_id DESC LIMIT 1)
		 ) AS leaf FROM heap_current_members m WHERE m.generation=? AND m.short_parent IS NOT NULL AND m.event_id IN (SELECT value FROM json_each(?)))
		 UPDATE heap_members AS m SET leaf=links.leaf,how='attached' FROM links WHERE m.generation=? AND m.event_id=links.event_id AND links.leaf IS NOT NULL`, id, string(keys), id)
			return err
		})
		if err != nil {
			return HeapStageReceipt{}, err
		}
	}
	err = s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
		return heapOne(tx.ExecContext(ctx, "UPDATE heap_generations SET state='staged' WHERE id=? AND space_id=? AND state='writing'", id, space))
	})
	return receipt, err
}

// PublishHeap atomically switches a complete tree and grants the first full
// build's receipts. Later evidence generations with the same profiles are valid.
func (s *Store) PublishHeap(ctx context.Context, auth model.Auth, space, id, algorithm string) error {
	err := s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
		var expected, active, state string
		var compatible bool
		err := tx.QueryRowContext(ctx, `SELECT h.expected_active,COALESCE(a.generation,''),h.state,
		 h.algorithm=? AND EXISTS(SELECT 1 FROM active_generations v JOIN generations g ON g.id=v.generation_id
		 WHERE v.space_id=h.space_id AND v.kind='vector' AND g.projection_profile_id=h.projection AND g.embedding_profile_id=h.embedding)
		 FROM heap_generations h LEFT JOIN heap_active a ON a.space_id=h.space_id WHERE h.id=? AND h.space_id=?`, algorithm, id, space).Scan(&expected, &active, &state, &compatible)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if active == id && state == "published" {
			return nil
		}
		if !compatible || active != expected || state != "staged" {
			return model.ErrConflict
		}
		if active == "" {
			if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO sleep_receipts SELECT event_id,revision FROM heap_current_members WHERE generation=? AND leaf IS NOT NULL`, id); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO heap_active VALUES(?,?) ON CONFLICT(space_id) DO UPDATE SET generation=excluded.generation", space, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE heap_generations SET state='published' WHERE id=?", id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE heap_generations SET state='obsolete' WHERE space_id=? AND id NOT IN (?,?)", space, id, active)
		return err
	})
	if err != nil {
		return err
	}
	// Mark obsolete inside the pointer transaction. Reclaim in bounded writes
	// afterwards; retrying a successful publication also finishes interrupted GC.
	for {
		done := false
		err = s.heapWrite(ctx, auth, space, id, func(tx *sql.Tx) error {
			var old string
			err := tx.QueryRowContext(ctx, "SELECT id FROM heap_generations WHERE space_id=? AND state='obsolete' LIMIT 1", space).Scan(&old)
			if errors.Is(err, sql.ErrNoRows) {
				done = true
				return nil
			}
			if err != nil {
				return err
			}
			r, err := tx.ExecContext(ctx, `DELETE FROM heap_members WHERE generation=? AND event_id IN
			 (SELECT event_id FROM heap_members WHERE generation=? LIMIT 4096)`, old, old)
			if err != nil {
				return err
			}
			n, err := r.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				_, err = tx.ExecContext(ctx, "DELETE FROM heap_generations WHERE id=?", old)
			}
			return err
		})
		if done || err != nil {
			return err
		}
	}
}
