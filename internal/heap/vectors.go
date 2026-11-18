// Package heap builds the numerical hierarchy of evidence messages.
package heap

import (
	"context"
	"errors"
	"math"

	"gonum.org/v1/gonum/blas"
	"gonum.org/v1/gonum/blas/blas32"
	"gonum.org/v1/gonum/mat"
)

func matrix(data []float32, rows, cols int) blas32.General {
	return blas32.General{Rows: rows, Cols: cols, Stride: cols, Data: data}
}

func normalize(row []float32) {
	var squared float64
	for _, x := range row {
		squared += float64(x) * float64(x)
	}
	inv := float32(1 / (math.Sqrt(squared) + 1e-12))
	for i := range row {
		row[i] *= inv
	}
}

// Transform updates the owned row-major matrix in place. Rows are sums of the
// active chunk vectors of one event, in the same order as providers.
func Transform(ctx context.Context, data []float32, dim int, providers []string) error {
	const pcs = 10
	n := len(providers)
	if dim <= pcs || n <= pcs || len(data)%dim != 0 || len(data)/dim != n {
		return errors.New("expected an event matrix with more than ten rows and dimensions")
	}
	type group struct {
		sum   []float64
		count int
	}
	groups := make(map[string]*group)
	for i, p := range providers {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := data[i*dim : (i+1)*dim]
		for _, v := range row {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return errors.New("non-finite event vector")
			}
		}
		normalize(row)
		g := groups[p]
		if g == nil {
			g = &group{sum: make([]float64, dim)}
			groups[p] = g
		}
		g.count++
		for j, v := range row {
			g.sum[j] += float64(v)
		}
	}
	for _, g := range groups {
		for j := range g.sum {
			g.sum[j] /= float64(g.count)
		}
	}
	mean := make([]float64, dim)
	for i, p := range providers {
		g := groups[p]
		row := data[i*dim : (i+1)*dim]
		for j := range row {
			row[j] -= float32(g.sum[j])
		}
		normalize(row)
		for j, v := range row {
			mean[j] += float64(v)
		}
	}
	for j := range mean {
		mean[j] /= float64(n)
	}
	// A bounded float32 multiply per block, accumulated in float64 as in C8.
	rows := min(n, 4096)
	centered := make([]float32, rows*dim)
	cross := make([]float32, dim*dim)
	cov := make([]float64, dim*dim)
	for start := 0; start < n; start += rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		count := min(rows, n-start)
		for i := range count {
			for j, v := range data[(start+i)*dim : (start+i+1)*dim] {
				centered[i*dim+j] = v - float32(mean[j])
			}
		}
		a := matrix(centered, count, dim)
		blas32.Gemm(blas.Trans, blas.NoTrans, 1, a, a, 0, matrix(cross, dim, dim))
		for i, v := range cross {
			cov[i] += float64(v)
		}
	}
	var eig mat.EigenSym
	if !eig.Factorize(mat.NewSymDense(dim, cov), true) {
		return errors.New("covariance eigensolver did not converge")
	}
	var basis mat.Dense
	eig.VectorsTo(&basis)
	top := make([]float32, dim*pcs)
	for j := range dim {
		for k := range pcs {
			top[j*pcs+k] = float32(basis.At(j, dim-pcs+k))
		}
	}
	axes := matrix(top, dim, pcs)
	projections := make([]float32, rows*pcs)
	for start := 0; start < n; start += rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		count := min(rows, n-start)
		block := matrix(data[start*dim:(start+count)*dim], count, dim)
		proj := matrix(projections, count, pcs)
		blas32.Gemm(blas.NoTrans, blas.NoTrans, 1, block, axes, 0, proj)
		blas32.Gemm(blas.NoTrans, blas.Trans, -1, proj, axes, 1, block)
		for i := range count {
			normalize(block.Data[i*dim : (i+1)*dim])
		}
	}
	return ctx.Err()
}
