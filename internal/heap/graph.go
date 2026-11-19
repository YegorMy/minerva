package heap

import (
	"context"
	"errors"
	"math"
	"slices"

	"gonum.org/v1/gonum/blas"
	"gonum.org/v1/gonum/blas/blas32"
)

type Edge struct {
	From, To int
	Weight   float64
}

const neighbors = 15

const Algorithm = "c8/v1-pc10-k15-stable-row-seed16"

// Graph returns the union of exact per-row top-15 neighbours of normalized
// vectors. Float32 BLAS multiplies tiles in parallel; no N-by-N score matrix
// is retained. Equal similarities prefer the smaller stable row index.
func Graph(ctx context.Context, data []float32, dim int) ([]Edge, error) {
	if dim <= 0 || len(data)%dim != 0 || len(data)/dim <= neighbors {
		return nil, errors.New("invalid kNN matrix")
	}
	n := len(data) / dim
	return graphWithTiles(ctx, data, dim, min(256, max(1, (32<<20)/(n*4))), n)
}

type topNeighbors struct {
	ids    [neighbors]int
	scores [neighbors]float32
	count  int
}

// selectScores is the top-k policy. Candidate IDs increase across tiles, so
// the stable-row policy keeps the earlier ID at an equal boundary score.
func (top *topNeighbors) selectScores(scores []float32, first, self int) {
	for j, value := range scores {
		id := first + j
		if id != self && (top.count < neighbors || value > top.scores[neighbors-1]) {
			top.add(id, value)
		}
	}
}

func (top *topNeighbors) add(id int, score float32) {
	pos := min(top.count, neighbors-1)
	for pos > 0 && score > top.scores[pos-1] {
		top.ids[pos] = top.ids[pos-1]
		top.scores[pos] = top.scores[pos-1]
		pos--
	}
	top.ids[pos] = id
	top.scores[pos] = score
	if top.count < neighbors {
		top.count++
	}
}

// Gonum distributes each tile over GOMAXPROCS workers. Scan candidate columns
// in source order, so equal scores have the same stable tie-break at any tile size.
func graphWithTiles(ctx context.Context, data []float32, dim, rows, cols int) ([]Edge, error) {
	if rows < 1 || cols < 1 || dim < 1 || len(data)%dim != 0 || len(data)/dim <= neighbors {
		return nil, errors.New("invalid kNN tiles or matrix")
	}
	n := len(data) / dim
	rows = min(rows, n)
	cols = min(cols, n)
	score := make([]float32, rows*cols)
	top := make([]topNeighbors, rows)
	edges := make([]Edge, 0, neighbors*n)
	for start := 0; start < n; start += rows {
		count := min(n-start, rows)
		clear(top[:count])
		left := matrix(data[start*dim:], count, dim)
		for first := 0; first < n; first += cols {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			width := min(n-first, cols)
			blas32.Gemm(blas.NoTrans, blas.Trans, 1, left, matrix(data[first*dim:], width, dim), 0, matrix(score, count, width))
			for i := range count {
				top[i].selectScores(score[i*width:(i+1)*width], first, start+i)
			}
		}
		for i, t := range top[:count] {
			at := start + i
			for rank, j := range t.ids {
				edges = append(edges, Edge{From: min(at, j), To: max(at, j), Weight: math.Max(1e-4, float64(t.scores[rank]))})
			}
		}
	}
	sortEdges(edges)
	return slices.CompactFunc(edges, func(a, b Edge) bool { return a.From == b.From && a.To == b.To }), nil
}

func sortEdges(edges []Edge) {
	slices.SortStableFunc(edges, func(a, b Edge) int {
		if a.From != b.From {
			return a.From - b.From
		}
		return a.To - b.To
	})
}
