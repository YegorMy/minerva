package minerva

import (
	"context"
	"math"
	"time"

	"github.com/YegorMy/minerva/internal/heap"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

type HeapBuildReceipt struct {
	Generation  string             `json:"generation"`
	InputVector string             `json:"input_vector"`
	Algorithm   string             `json:"algorithm"`
	Dimension   int                `json:"dimension"`
	Vectors     int                `json:"input_vectors"`
	Short       int                `json:"short"`
	Skipped     int                `json:"skipped"`
	Nodes       [4]int             `json:"nodes"`
	Seconds     map[string]float64 `json:"seconds"`
}

func (s *Service) HeapStatus(ctx context.Context, auth model.Auth, space string) (model.HeapStatus, error) {
	store, ok := s.core.Repo.(*sqlite.Store)
	if !ok {
		return model.HeapStatus{}, model.ErrInvalid
	}
	return store.HeapStatus(ctx, auth, space)
}

// BuildHeap builds locally from existing evidence. observe receives phase
// transitions on the caller's goroutine; timings include each completed phase.
func (s *Service) BuildHeap(ctx context.Context, auth model.Auth, space string, observe func(string)) (HeapBuildReceipt, error) {
	r := HeapBuildReceipt{Algorithm: heap.Algorithm, Seconds: make(map[string]float64)}
	store, ok := s.core.Repo.(*sqlite.Store)
	if !ok {
		return r, model.ErrInvalid
	}
	var phase string
	var started time.Time
	next := func(name string) {
		if phase != "" {
			r.Seconds[phase] = time.Since(started).Seconds()
		}
		phase = name
		started = time.Now()
		if name != "" && observe != nil {
			observe(name)
		}
	}
	next("export")
	in, err := store.BeginHeapInput(ctx, auth, space, heap.Algorithm)
	if err != nil {
		return r, err
	}
	n := len(in.Vectors)
	r.Generation, r.InputVector, r.Vectors, r.Short, r.Dimension = in.Draft, in.VectorGeneration, n, len(in.Short), in.Dimension
	var levels [4]heap.Level
	if n > 15 {
		next("v2")
		if err := heap.Transform(ctx, in.Data, in.Dimension, in.Providers); err != nil {
			return r, err
		}
		next("knn")
		edges, err := heap.Graph(ctx, in.Data, in.Dimension)
		if err != nil {
			return r, err
		}
		in.Data = nil
		next("leiden")
		targets := heapTargets(n)
		levels, err = heap.Hierarchy(ctx, n, edges, targets)
		if err != nil {
			return r, err
		}
	} else if n > 0 {
		// A single leaf keeps tiny spaces navigable before they can supply 15 neighbours.
		levels[0] = heap.Level{Count: 1, Membership: make([]int, n)}
		for i := 1; i < len(levels); i++ {
			levels[i] = heap.Level{Count: 1, Membership: []int{0}}
		}
	}
	for i, l := range levels {
		r.Nodes[i] = l.Count
	}
	next("stage")
	staged, err := store.StageHeap(ctx, auth, space, in.Draft, levels, in.Vectors, in.Short)
	if err != nil {
		return r, err
	}
	r.Skipped = staged.Skipped
	next("labels")
	if err := store.BuildHeapLabels(ctx, auth, space, in.Draft); err != nil {
		return r, err
	}
	next("publish")
	if err := store.PublishHeap(ctx, auth, space, in.Draft, heap.Algorithm); err != nil {
		return r, err
	}
	next("")
	return r, nil
}

// Each level has the calibrated mean branching factor of the C8 hierarchy.
func heapTargets(n int) (targets [4]int) {
	for i, ratio := range [4]float64{18, 3.4, 8.8, 10.5} {
		n = max(1, int(math.RoundToEven(float64(n)/ratio)))
		targets[i] = n
	}
	return targets
}

func (s *Service) ListHeapNodes(ctx context.Context, auth model.Auth, r model.HeapBrowseRequest) (model.HeapPage, error) {
	store, ok := s.core.Repo.(*sqlite.Store)
	if !ok {
		return model.HeapPage{}, model.ErrInvalid
	}
	return store.BrowseHeap(ctx, auth, r, false)
}
func (s *Service) OpenHeapNode(ctx context.Context, auth model.Auth, r model.HeapBrowseRequest) (model.HeapPage, error) {
	store, ok := s.core.Repo.(*sqlite.Store)
	if !ok {
		return model.HeapPage{}, model.ErrInvalid
	}
	return store.BrowseHeap(ctx, auth, r, true)
}
func (s *Service) HeapPath(ctx context.Context, auth model.Auth, r model.HeapPathRequest) (model.HeapPath, error) {
	store, ok := s.core.Repo.(*sqlite.Store)
	if !ok {
		return model.HeapPath{}, model.ErrInvalid
	}
	return store.HeapPath(ctx, auth, r)
}
