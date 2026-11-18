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

// Graph returns the union of exact per-row top-15 neighbours of normalized
// vectors. Float32 BLAS multiplies tiles in parallel; no N-by-N score matrix
// is retained. Equal similarities prefer the smaller stable row index.
func Graph(ctx context.Context, data []float32, dim int) ([]Edge, error) {
	if dim <= 0 || len(data)%dim != 0 || len(data)/dim <= neighbors {
		return nil, errors.New("invalid kNN matrix")
	}
	n := len(data) / dim
	rows := min(n, max(1, min(256, (32<<20)/(n*4))))
	score := make([]float32, rows*n)
	all := matrix(data, n, dim)
	edges := make([]Edge, 0, neighbors*n)
	for start := 0; start < n; start += rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		count := min(n-start, rows)
		blas32.Gemm(blas.NoTrans, blas.Trans, 1, matrix(data[start*dim:], count, dim), all, 0, matrix(score, count, n))
		for i := range count {
			at := start + i
			var best [neighbors]int
			filled := 0
			sim := score[i*n : (i+1)*n]
			for candidate, value := range sim {
				if candidate == at {
					continue
				}
				if filled == neighbors && value <= sim[best[neighbors-1]] {
					continue
				}
				pos := min(filled, neighbors-1)
				for pos > 0 && value > sim[best[pos-1]] {
					best[pos] = best[pos-1]
					pos--
				}
				best[pos] = candidate
				if filled < neighbors {
					filled++
				}
			}
			for _, j := range best {
				edges = append(edges, Edge{From: min(at, j), To: max(at, j), Weight: math.Max(1e-4, float64(sim[j]))})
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
