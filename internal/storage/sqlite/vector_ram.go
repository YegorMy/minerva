package sqlite

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"sort"

	"aluna/minerva/model"
)

// Protected by Store.mu. Each slot retains one whole requested generation, not
// just the returned neighbors. The store's shared lock prevents purge/rowid reuse.
type vectorRAM struct {
	slots [2]*ramGeneration
}

type ramGeneration struct {
	space, generation, profile string
	sourceOrdered              bool // ids are in canonical span order for a republished evidence copy
	ids                        []int64
	vectors                    []float32
	norms                      []float64
}

type vectorNeighbor struct {
	id   int64
	dist float64
}

func nearerVector(a, b vectorNeighbor) bool {
	if a.dist != b.dist {
		return a.dist < b.dist
	}
	return a.id < b.id
}

// A max-heap: the worst retained neighbor is replaced first.
type vectorHeap []vectorNeighbor

func (h vectorHeap) Len() int           { return len(h) }
func (h vectorHeap) Less(i, j int) bool { return nearerVector(h[j], h[i]) }
func (h vectorHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *vectorHeap) Push(v any)        { *h = append(*h, v.(vectorNeighbor)) }
func (h *vectorHeap) Pop() any {
	last := len(*h) - 1
	v := (*h)[last]
	*h = (*h)[:last]
	return v
}

func (s *Store) ramVectorIDs(ctx context.Context, tx querier, space string, m model.GenerationManifest, ep model.EmbeddingProfile, query []float32, k int) ([]int64, error) {
	slot := 0
	if m.Kind == model.GenerationBeliefVector {
		slot = 1
	}
	g := s.vectorRAM.slots[slot]
	if g == nil || g.space != space || g.generation != m.ID || g.profile != ep.ID {
		// Drop the previous generation before allocating its replacement. No text,
		// policy decisions, current heads or final results are cached.
		s.vectorRAM.slots[slot] = nil
		var err error
		g, err = loadRAMGeneration(ctx, tx, space, m.ID, ep)
		if err != nil {
			return nil, err
		}
		s.vectorRAM.slots[slot] = g
	}
	return nearestRAM(ctx, g, ep, query, k, nil)
}

// An optional rowid set is tested before accessing a vector or doing any dot products.
func nearestRAM(ctx context.Context, g *ramGeneration, ep model.EmbeddingProfile, query []float32, k int, eligible map[int64]bool) ([]int64, error) {
	queryNorm := cosineNorm(query)
	h := make(vectorHeap, 0, k)
	for i, id := range g.ids {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if eligible != nil && !eligible[id] {
			continue
		}
		start := i * ep.Dimensions
		distance := cosineDistance(query, g.vectors[start:start+ep.Dimensions], queryNorm, g.norms[i])
		if math.IsNaN(float64(distance)) {
			return nil, fmt.Errorf("undefined cosine distance: %w", model.ErrInvalid)
		}
		tieID := id
		if g.sourceOrdered {
			tieID = int64(i)
		}
		candidate := vectorNeighbor{tieID, float64(distance)}
		if len(h) < k {
			heap.Push(&h, candidate)
		} else if nearerVector(candidate, h[0]) {
			h[0] = candidate
			heap.Fix(&h, 0)
		}
	}
	sort.Slice(h, func(i, j int) bool { return nearerVector(h[i], h[j]) })
	ids := make([]int64, len(h))
	for i, v := range h {
		ids[i] = v.id
		if g.sourceOrdered {
			ids[i] = g.ids[v.id]
		}
	}
	return ids, nil
}

func loadRAMGeneration(ctx context.Context, tx querier, space, gen string, ep model.EmbeddingProfile) (*ramGeneration, error) {
	// A published manifest can outlive purged vectors. Count physical rows.
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+vecTable(gen)).Scan(&n); err != nil {
		return nil, err
	}
	if n < 0 || ep.Dimensions <= 0 || n > int(^uint(0)>>1)/ep.Dimensions {
		return nil, model.ErrInvalid
	}
	g := &ramGeneration{space: space, generation: gen, profile: ep.ID, ids: make([]int64, n), vectors: make([]float32, n*ep.Dimensions), norms: make([]float64, n)}
	query := "SELECT -1,doc_rowid,embedding FROM " + vecTable(gen)
	var args []any
	if evidenceSlot(gen) != gen {
		// Sort only row IDs before fetching blobs. Sorting entire vectors would
		// write an extra copy of the embedding matrix to temporary storage.
		g.sourceOrdered = true
		query = "WITH ordered AS MATERIALIZED (SELECT p.doc_rowid,row_number() OVER (ORDER BY " + spanOrder + ")-1 AS pos FROM index_documents d JOIN index_document_spans p ON p.doc_rowid=d.rowid WHERE d.generation_id=?) SELECT ordered.pos,v.doc_rowid,v.embedding FROM ordered CROSS JOIN " + vecTable(gen) + " v ON v.doc_rowid=ordered.doc_rowid"
		args = []any{evidenceSlot(gen)}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var raw sql.RawBytes
		if i >= n {
			return nil, model.ErrConflict
		}
		var pos int
		var id int64
		if err := rows.Scan(&pos, &id, &raw); err != nil {
			return nil, err
		}
		if len(raw) != ep.Dimensions*4 {
			return nil, model.ErrInvalid
		}
		if !g.sourceOrdered {
			pos = i
		}
		if pos < 0 || pos >= n {
			return nil, model.ErrConflict
		}
		g.ids[pos] = id
		v := g.vectors[pos*ep.Dimensions : (pos+1)*ep.Dimensions]
		for j := range v {
			v[j] = math.Float32frombits(binary.LittleEndian.Uint32(raw[j*4:]))
		}
		if err := checkVector(ep, v); err != nil {
			return nil, err
		}
		g.norms[pos] = cosineNorm(v)
		i++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if i != n {
		return nil, model.ErrConflict
	}
	return g, nil
}

// Match pinned modernc sqlite-vec's scalar cosine exactly: round each product
// and accumulation to float32, sqrt in float64, then round the final distance.
// Declared normalized vectors still use cosine; the 1e-3 norm tolerance matters.
func cosineNorm(v []float32) float64 {
	var magnitude float32
	for _, f := range v {
		magnitude += float32(f * f)
	}
	return math.Sqrt(float64(magnitude))
}

func cosineDistance(a, b []float32, aNorm, bNorm float64) float32 {
	var dot float32
	for i, x := range a {
		dot += float32(x * b[i])
	}
	return float32(1 - float64(dot)/(aNorm*bNorm))
}
