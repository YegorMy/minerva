package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// Under Store.mu. A publish withdraws the matrix before the worker can edit it.
// Queries for pins other than the visible generation keep using SQLite.
// users counts searches walking a published matrix: they Add under mu while ready
// is set, and the worker waits for them after withdrawing ready, before any edit.
type ownerVectorCache struct {
	users    sync.WaitGroup
	space    string
	cancel   context.CancelFunc
	done     chan struct{}
	wake     chan struct{}
	revision uint64
	reset    bool
	ready    *ownerMatrix
	pending  map[string]map[string]bool // committed changes to physical slots
}

func (c *ownerVectorCache) invalidate(reset bool) {
	c.revision++
	c.ready = nil
	c.reset = c.reset || reset
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (s *Store) recordVectorChanges(space, slot string, keys []string) {
	c := s.ownerRAM
	if c == nil || c.space != space || len(keys) == 0 {
		return
	}
	if c.pending[slot] == nil {
		c.pending[slot] = map[string]bool{}
	}
	for _, key := range keys {
		c.pending[slot][key] = true
	}
}

// Only the worker edits these rows. Each vector has its own backing array so
// appending rows or reconciling another physical copy never copies the matrix.
type ownerMatrix struct {
	profile, gen string
	rows         []ownerVector
	index        map[string]int             // content-addressed document ID -> position
	dirty        map[string]map[string]bool // keys which may differ from each verified slot
}

type ownerVector struct {
	key    string
	vector []float32
	norm   float64
	source ownerSource
}

// ownerSource is where a row's text was said, never whether an automatic quote may use it:
// labels and areas change without a new generation, so the decision is made per search.
type ownerSource struct {
	conversation, event string
	revision, ordinal   int64
	ordered             bool // a journal position exists; other sources have none
}

// sourceColumns are the nullable coordinates a row query selects beside its vector.
type sourceColumns struct {
	conversation, event sql.NullString
	revision, ordinal   sql.NullInt64
}

const sourceSelect = "e.conversation_id,p.event_id,p.revision,o.ordinal"
const sourceJoin = " LEFT JOIN index_document_spans p ON p.doc_rowid=d.rowid LEFT JOIN events e ON e.id=p.event_id LEFT JOIN session_event_order o ON o.event_id=e.id"

func (c *sourceColumns) dest() []any {
	return []any{&c.conversation, &c.event, &c.revision, &c.ordinal}
}

func (c sourceColumns) source() ownerSource {
	return ownerSource{c.conversation.String, c.event.String, c.revision.Int64, c.ordinal.Int64, c.ordinal.Valid}
}

func scanValues[T string | int64](ctx context.Context, q querier, query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	return values, rows.Err()
}

func (s *Store) RunEvidenceVectorCache(ctx context.Context, space string, logf func(string, ...any)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := &ownerVectorCache{space: space, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1), pending: map[string]map[string]bool{}}
	s.mu.Lock()
	if s.ownerRAM != nil || space == "" || s.journal == nil {
		s.mu.Unlock()
		return
	}
	s.ownerRAM = c
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.ownerRAM = nil; close(c.done); s.mu.Unlock() }()
	var matrix *ownerMatrix
	for ctx.Err() == nil {
		start := time.Now()
		var gen, mode string
		var n, read int
		var installed bool
		err := s.readerSnapshot(ctx, func(q querier) error {
			// Pin WAL before draining changes. The same lock covers commit + notification.
			s.mu.Lock()
			m, err := scanGen(q.QueryRowContext(ctx, "SELECT "+genCols+" FROM generations WHERE id=(SELECT generation_id FROM active_generations WHERE space_id=? AND kind='vector')", space))
			select {
			case <-c.wake:
			default:
			} // this snapshot includes all preceding notifications
			rev, pending, reset := c.revision, c.pending, c.reset
			c.pending = map[string]map[string]bool{}
			c.reset = false
			c.ready = nil
			s.mu.Unlock()
			c.users.Wait() // searches walking the withdrawn matrix finish before the worker edits it
			if err != nil {
				return err
			}
			gen = m.ID
			var ep model.EmbeddingProfile
			if err := loadProfile(ctx, q, "embedding_profiles", m.EmbeddingProfileID, &ep); err != nil {
				return err
			}
			if ep.Metric != "cosine" {
				matrix = nil
				return nil
			}
			if matrix == nil || matrix.profile != ep.ID {
				matrix = &ownerMatrix{profile: ep.ID, index: map[string]int{}, dirty: map[string]map[string]bool{}}
			} else if reset {
				clear(matrix.dirty) // Reconcile the same backing vectors against the full slot.
			}
			for slot, keys := range pending {
				if d := matrix.dirty[slot]; d != nil {
					for key := range keys {
						d[key] = true
					}
				}
			}
			// Forget GC'd slots, including those from previous full builds.
			slots, err := scanValues[string](ctx, q, "SELECT c.slot FROM evidence_copies c JOIN generations g ON g.id=c.generation_id WHERE g.space_id=? AND g.kind='vector'", space)
			if err != nil {
				return err
			}
			for slot := range matrix.dirty {
				if !slices.Contains(slots, slot) {
					delete(matrix.dirty, slot)
				}
			}
			mode, read, err = matrix.refresh(ctx, q, m, ep)
			if err != nil {
				return err
			}
			n = len(matrix.index)
			s.mu.Lock()
			if rev == c.revision && ctx.Err() == nil {
				c.ready = matrix
				installed = true
			}
			s.mu.Unlock()
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		var retry <-chan time.Time
		if err != nil {
			if matrix != nil {
				// A partial reconcile is never served. Retry its rows against the full slot.
				s.mu.Lock()
				c.ready = nil
				s.mu.Unlock()
				c.users.Wait()
				clear(matrix.dirty)
			}
			if !errors.Is(err, model.ErrNotFound) {
				if logf != nil {
					logf("vector_ram stage=retry generation=%s elapsed_ms=%d err=%v", gen, time.Since(start).Milliseconds(), err)
				}
				if mode == "delta" {
					continue
				} // retry immediately from the authoritative full slot
				retry = time.After(time.Minute)
			}
		} else if mode != "" && logf != nil {
			logf("vector_ram stage=%s generation=%s documents=%d vectors_read=%d installed=%t elapsed_ms=%d", mode, gen, n, read, installed, time.Since(start).Milliseconds())
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-retry:
		}
	}
}

func (g *ownerMatrix) refresh(ctx context.Context, q querier, m model.GenerationManifest, ep model.EmbeddingProfile) (string, int, error) {
	slot := evidenceSlot(m.ID)
	dirty, verified := g.dirty[slot]
	buffer := make([]float32, ep.Dimensions)
	read := 0
	// A changed row invalidates that key in every OTHER verified slot. This
	// also covers equal text that acquired different float32 values (X/Y/Z).
	changed := func(key string) {
		for other, keys := range g.dirty {
			if other != slot {
				keys[key] = true
			}
		}
	}
	remove := func(key string) {
		if i, ok := g.index[key]; ok {
			g.rows[i] = ownerVector{}
			delete(g.index, key)
			changed(key)
		}
	}
	put := func(key string, raw []byte, source ownerSource) error {
		read++
		if err := decodeVector(raw, buffer, ep); err != nil {
			return err
		}
		i, ok := g.index[key]
		if ok {
			g.rows[i].source = source
			if slices.EqualFunc(g.rows[i].vector, buffer, func(a, b float32) bool { return math.Float32bits(a) == math.Float32bits(b) }) {
				return nil
			}
		}
		if !ok {
			i = len(g.rows)
			g.index[key] = i
			g.rows = append(g.rows, ownerVector{key: key, vector: make([]float32, len(buffer)), source: source})
		}
		copy(g.rows[i].vector, buffer)
		g.rows[i].norm = cosineNorm(buffer)
		changed(key)
		return nil
	}
	table := vecTable(m.ID)
	mode := "delta"
	if verified {
		for key := range dirty {
			var raw []byte
			var src sourceColumns
			err := q.QueryRowContext(ctx, "SELECT v.embedding,"+sourceSelect+" FROM index_documents d CROSS JOIN "+table+" v ON v.doc_rowid=d.rowid"+sourceJoin+" WHERE d.generation_id=? AND d.id=?", slot, key).Scan(append([]any{&raw}, src.dest()...)...)
			if errors.Is(err, sql.ErrNoRows) {
				remove(key)
				continue
			}
			if err != nil {
				return mode, read, err
			}
			if err := put(key, raw, src.source()); err != nil {
				return mode, read, err
			}
		}
		if m.Vectors == nil || int64(len(g.index)) != *m.Vectors {
			return mode, read, fmt.Errorf("delta row count: %w", model.ErrConflict)
		}
	} else {
		mode = "verify_slot"
		if len(g.dirty) == 0 {
			mode = "full"
		}
		seen := make([]bool, len(g.rows))
		rows, err := q.QueryContext(ctx, "SELECT d.id,v.embedding,"+sourceSelect+" FROM "+table+" v CROSS JOIN index_documents d ON d.rowid=v.doc_rowid"+sourceJoin+" WHERE d.generation_id=?", slot)
		if err != nil {
			return mode, read, err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			var raw sql.RawBytes
			var src sourceColumns
			if err := rows.Scan(append([]any{&key, &raw}, src.dest()...)...); err != nil {
				return mode, read, err
			}
			if i, ok := g.index[key]; ok && i < len(seen) {
				seen[i] = true
			}
			if err := put(key, raw, src.source()); err != nil {
				return mode, read, err
			}
		}
		if err := rows.Err(); err != nil {
			return mode, read, err
		}
		for i, ok := range seen {
			if !ok && g.rows[i].key != "" {
				remove(g.rows[i].key)
			}
		}
		var count int
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			return mode, read, err
		}
		if count != read || count != len(g.index) {
			return mode, read, fmt.Errorf("full row count: %w", model.ErrConflict)
		}
		g.rows = slices.DeleteFunc(g.rows, func(v ownerVector) bool { return v.key == "" })
		for i, v := range g.rows {
			g.index[v.key] = i
		}
	}
	g.dirty[slot] = map[string]bool{}
	g.gen = m.ID
	return mode, read, nil
}

// holdOwnerMatrix returns the published matrix for exactly this generation and
// profile, kept stable until the caller's c.users.Done.
func (s *Store) holdOwnerMatrix(ctx context.Context, space, gen, profile string) (*ownerVectorCache, *ownerMatrix) {
	defer s.lockPrimary(ctx)()
	c := s.ownerRAM
	if c == nil || c.ready == nil || c.space != space || c.ready.gen != gen || c.ready.profile != profile {
		return nil, nil
	}
	c.users.Add(1)
	return c, c.ready
}

// ownerNeighbors reports ok=false when no matrix applies or its rows disagree
// with the caller's snapshot; the caller then uses SQL.
func (s *Store) ownerNeighbors(ctx context.Context, q querier, space, gen, profile string, query []float32, k int, scope *model.SourceScope, conversations []string, auto *storage.AutoSelection) (ids []int64, ok bool, err error) {
	c, m := s.holdOwnerMatrix(ctx, space, gen, profile)
	if m == nil {
		return nil, false, nil
	}
	defer c.users.Done()
	ids, err = m.neighbors(ctx, q, space, query, k, scope, conversations, auto)
	if errors.Is(err, model.ErrConflict) {
		s.mu.Lock()
		if c.ready == m {
			c.invalidate(true)
		}
		s.mu.Unlock()
		return nil, false, nil
	}
	return ids, true, err
}

func (g *ownerMatrix) neighbors(ctx context.Context, q querier, space string, query []float32, k int, scope *model.SourceScope, conversations []string, auto *storage.AutoSelection) ([]int64, error) {
	order := "d.rowid"
	if evidenceSlot(g.gen) != g.gen {
		order = spanOrder
	}
	var positions []int
	count := len(g.rows)
	if scope != nil {
		querySQL, args := scopedDocuments("d.id", space, g.gen, *scope, conversations)
		keys, err := scanValues[string](ctx, q, querySQL+" ORDER BY "+order, args...)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			i, ok := g.index[key]
			if !ok {
				return nil, model.ErrConflict
			}
			positions = append(positions, i)
		}
		count = len(positions)
	}
	var admits *autoFilter
	if auto != nil {
		admits = newAutoFilter(auto)
	}
	timed := ownertrace.From(ctx).Branch("owner_ram")
	nearest, err := nearestCosine(ctx, query, k, count, func(i int) (int64, []float32, float64) {
		pos := i
		if scope != nil {
			pos = positions[i]
		}
		v := &g.rows[pos]
		if admits != nil && !admits.admits(v.source) {
			return int64(i), nil, 0
		}
		return int64(i), v.vector, v.norm
	})
	timed()
	if err != nil || len(nearest) == 0 {
		return nil, err
	}
	type match struct {
		Key      string
		Distance float64
	}
	matches := make([]match, len(nearest))
	for i, n := range nearest {
		pos := int(n.id)
		if scope != nil {
			pos = positions[pos]
		}
		matches[i] = match{g.rows[pos].key, n.dist}
	}
	raw, err := json.Marshal(matches)
	if err != nil {
		return nil, err
	}
	from := "json_each(?) j CROSS JOIN index_documents d"
	if evidenceSlot(g.gen) != g.gen {
		from += " JOIN index_document_spans p ON p.doc_rowid=d.rowid"
	}
	ids, err := scanValues[int64](ctx, q, "SELECT d.rowid FROM "+from+" WHERE d.generation_id=? AND d.id=json_extract(j.value,'$.Key') ORDER BY json_extract(j.value,'$.Distance'),"+order, string(raw), evidenceSlot(g.gen))
	if err == nil && len(ids) != len(matches) {
		return nil, model.ErrConflict
	}
	return ids, err
}
