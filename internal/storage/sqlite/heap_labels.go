package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

const heapLabelVersion = "fts-kl/v1"

type heapNodeKey struct{ level, id int }
type heapTerm struct {
	word   string
	score  float64
	hits   int
	source model.SourceRef
}
type labelNode struct {
	key               heapNodeKey
	parent            *labelNode
	size, hits, stamp int
	source            model.SourceRef
	best              []heapTerm
}
type labelMember struct {
	ref   model.SourceRef
	leaf  *labelNode
	stamp int
}

// Score distinct messages containing a word against the containing node. Every
// candidate carries an exact current source; repeats within a message count once.
func (s *Store) BuildHeapLabels(ctx context.Context, auth model.Auth, space, id string) error {
	s.mu.Lock()
	err := s.mutateAuth(ctx, auth, space, id)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	reader, err := openReadOnly(ctx, s.root, s.blobs, false)
	if err != nil {
		return err
	}
	defer reader.Close()
	tx, err := reader.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(ctx, "SELECT state FROM heap_generations WHERE id=? AND space_id=?", id, space).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	if err != nil {
		return err
	}
	if state != "staged" {
		return model.ErrConflict
	}
	// event_fts already contains the tokenized canonical visible text. Join
	// current revision membership once, then count terms in the existing FTS.
	rows, err := tx.QueryContext(ctx, `SELECT f.rowid,m.event_id,m.revision,m.leaf,n.parent,p.parent,q.parent
	 FROM event_fts f CROSS JOIN heap_current_members m ON m.generation=? AND m.event_id=f.event_id AND m.leaf IS NOT NULL
	 JOIN heap_nodes n ON n.generation=m.generation AND n.level=1 AND n.node=m.leaf
	 JOIN heap_nodes p ON p.generation=m.generation AND p.level=2 AND p.node=n.parent
	 JOIN heap_nodes q ON q.generation=m.generation AND q.level=3 AND q.node=p.parent
	 WHERE f.space_id=?`, id, space)
	if err != nil {
		return err
	}
	defer rows.Close()
	corpus := new(labelNode)
	members := map[int64]*labelMember{}
	nodes := map[heapNodeKey]*labelNode{}
	for rows.Next() {
		var row int64
		var ref model.SourceRef
		var path [4]int
		if err := rows.Scan(&row, &ref.EventID, &ref.Revision, &path[0], &path[1], &path[2], &path[3]); err != nil {
			return err
		}
		if s.gate != nil {
			if err := s.authorize(ctx, auth, space, policy.SourceRead, ref.EventID); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
		}
		parent := corpus
		corpus.size++
		for i := len(path) - 1; i >= 0; i-- {
			key := heapNodeKey{i + 1, path[i]}
			n := nodes[key]
			if n == nil {
				n = &labelNode{key: key, parent: parent}
				nodes[key] = n
			}
			n.size++
			parent = n
		}
		members[row] = &labelMember{ref: ref, leaf: parent}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(members) > 0 {
		if err := rankHeapTerms(ctx, tx, members, corpus); err != nil {
			return err
		}
	}
	if err := tx.Rollback(); err != nil {
		return err
	}
	return s.heapWrite(ctx, auth, space, id, func(w *sql.Tx) error {
		if err := heapOne(w.ExecContext(ctx, "UPDATE heap_generations SET label_version=? WHERE id=? AND space_id=? AND state='staged'", heapLabelVersion, id, space)); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, "DELETE FROM heap_node_terms WHERE generation=?", id); err != nil {
			return err
		}
		stmt, err := w.PrepareContext(ctx, `INSERT INTO heap_node_terms(generation,level,node,rank,term,event_id,revision)
		 SELECT ?,?,?,?,?,event_id,revision FROM heap_current_members WHERE generation=? AND event_id=? AND revision=?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, n := range nodes {
			for i, w := range n.best {
				if _, err := stmt.ExecContext(ctx, id, n.key.level, n.key.id, i, w.word, id, w.source.EventID, w.source.Revision); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func rankHeapTerms(ctx context.Context, tx *sql.Tx, members map[int64]*labelMember, corpus *labelNode) error {
	rows, err := tx.QueryContext(ctx, "SELECT term,doc FROM heap_term_vocab ORDER BY term")
	if err != nil {
		return err
	}
	defer rows.Close()
	var word string
	var stamp int
	var touched []*labelNode
	flush := func() {
		for _, n := range touched {
			if n.hits < 2 {
				continue
			}
			p := float64(n.hits+1) / float64(n.size+2)
			q := float64(n.parent.hits+1) / float64(n.parent.size+2)
			if p <= q {
				continue
			}
			score := p * math.Log(p/q)
			term := heapTerm{word, score, n.hits, n.source}
			// FTS emits terms in lexical order, so an exact tie keeps the earlier word.
			at := len(n.best)
			for at > 0 {
				prev := n.best[at-1]
				if prev.score > score || prev.score == score && prev.hits >= n.hits {
					break
				}
				at--
			}
			if at < 5 {
				n.best = slices.Insert(n.best, at, term)
				if len(n.best) > 5 {
					n.best = n.best[:5]
				}
			}
		}
	}
	for rows.Next() {
		var term string
		var doc int64
		if err := rows.Scan(&term, &doc); err != nil {
			return err
		}
		m := members[doc]
		if m == nil {
			continue
		}
		if term != word {
			flush()
			touched = touched[:0]
			corpus.hits = 0
			word = term
			stamp++
		}
		if m.stamp == stamp {
			continue
		}
		m.stamp = stamp
		corpus.hits++
		for n := m.leaf; n != corpus; n = n.parent {
			if n.stamp != stamp {
				n.stamp = stamp
				n.hits = 0
				n.source = m.ref
				touched = append(touched, n)
			}
			n.hits++
			if m.ref.EventID < n.source.EventID {
				n.source = m.ref
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	flush()
	return nil
}

// heapTerms reads only witnesses still visible to this caller in the exact
// generation. It is called while Store.mu pins the reader's generation.
func (s *Store) heapTerms(ctx context.Context, auth model.Auth, space, gen string, level, node int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.term,t.event_id FROM heap_node_terms t JOIN heap_current_members m
	 ON m.generation=t.generation AND m.event_id=t.event_id AND m.revision=t.revision WHERE t.generation=? AND t.level=? AND t.node=? ORDER BY t.rank`, gen, level, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	terms := []string{}
	for rows.Next() {
		var term, id string
		if err := rows.Scan(&term, &id); err != nil {
			return nil, err
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, id); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		terms = append(terms, term)
	}
	return terms, rows.Err()
}
