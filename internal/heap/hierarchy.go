package heap

import (
	"context"
	"errors"
	"math"
	"slices"
)

// Hierarchy returns a leaf label per input event and one parent label per
// cluster at each higher level. targets are counts for L1 through L4.
func Hierarchy(ctx context.Context, n int, edges []Edge, targets [4]int) ([4]Level, error) {
	return hierarchyWithBudget(ctx, n, edges, targets, 8)
}

func hierarchyWithBudget(ctx context.Context, n int, edges []Edge, targets [4]int, budget int) ([4]Level, error) {
	var levels [4]Level
	if budget < 1 || budget > 8 {
		return levels, errors.New("invalid resolution search budget")
	}
	if n < 1 || uint64(n) > math.MaxUint32 {
		return levels, errors.New("invalid vertex count")
	}
	for i, t := range targets {
		if t < 1 || t > n || i > 0 && t > targets[i-1] {
			return levels, errors.New("invalid hierarchy targets")
		}
	}
	for _, e := range edges {
		if e.From < 0 || e.To < 0 || e.From >= n || e.To >= n || e.From == e.To || e.Weight <= 0 || math.IsNaN(e.Weight) || math.IsInf(e.Weight, 0) {
			return levels, errors.New("invalid kNN edge")
		}
	}
	size := make([]int, n)
	for i := range size {
		size[i] = 1
	}
	g := newNetwork(edges, size)
	for i, target := range targets {
		level, err := nearestLevel(ctx, g, target, budget)
		if err != nil {
			return levels, err
		}
		levels[i] = level
		if i == len(targets)-1 {
			break
		}
		if i == 0 {
			g.edges = slices.Clone(g.edges)
			for j := range g.edges {
				g.edges[j].Weight = 1
			}
		}
		// Higher levels count original kNN edges between children, dropping
		// links internal to a child. Each child becomes one input vertex.
		g = g.contract(level.Membership, level.Count, false)
		for j := range g.size {
			g.size[j] = 1
		}
	}
	return levels, nil
}
