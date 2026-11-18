package heap

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// NMI uses arithmetic mean entropy, as in igraph.compare_communities.
func nmi(a, b []int) float64 {
	na, nb := map[int]int{}, map[int]int{}
	pairs := map[[2]int]int{}
	for i, x := range a {
		na[x]++
		nb[b[i]]++
		pairs[[2]int{x, b[i]}]++
	}
	n := float64(len(a))
	entropy := func(counts map[int]int) float64 {
		v := 0.
		for _, k := range counts {
			p := float64(k) / n
			v -= p * math.Log(p)
		}
		return v
	}
	h := entropy(na) + entropy(nb)
	if h == 0 {
		return 1
	}
	mi := 0.
	for p, k := range pairs {
		mi += float64(k) / n * math.Log(n*float64(k)/(float64(na[p[0]])*float64(nb[p[1]])))
	}
	return 2 * mi / h
}
func purity(communities, labels []int) float64 {
	count := make(map[[2]int]int)
	best := make(map[int]int)
	total := 0
	for i, label := range labels {
		if label == 0 {
			continue
		}
		c := communities[i]
		key := [2]int{c, label}
		count[key]++
		best[c] = max(best[c], count[key])
		total++
	}
	if total == 0 {
		return 0
	}
	right := 0
	for _, v := range best {
		right += v
	}
	return float64(right) / float64(total)
}

func TestReferenceParity(t *testing.T) {
	dir := os.Getenv("MINERVA_HEAP_PARITY_DIR")
	if dir == "" {
		dir = "testdata/c8-small"
	}
	meta, err := os.ReadFile(filepath.Join(dir, "reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Rows, Dim int
		Providers []string
		Targets   [4]int
		Gold      [4][]int
		Counts    [4]int
		V2Head    []float32 `json:"v2_head"`
		Project   []int
	}
	if err = json.Unmarshal(meta, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Providers) != f.Rows || len(f.Project) != f.Rows || f.Rows <= neighbors || f.Dim <= 10 {
		t.Fatal("invalid fixture shape")
	}
	labeled := 0
	for _, project := range f.Project {
		if project != 0 {
			labeled++
		}
	}
	ctx := context.Background()
	var edges []Edge
	if graphFile := os.Getenv("MINERVA_HEAP_FROZEN_GRAPH"); graphFile != "" {
		fh, err := os.Open(graphFile)
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Close()
		var row [16]byte
		reader := bufio.NewReader(fh)
		for {
			_, err := io.ReadFull(reader, row[:])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			edges = append(edges, Edge{int(binary.LittleEndian.Uint32(row[:])), int(binary.LittleEndian.Uint32(row[4:])), math.Float64frombits(binary.LittleEndian.Uint64(row[8:]))})
		}
	} else {
		v := readVectors(t, filepath.Join(dir, "raw.f32"), f.Dim)
		if len(v) != f.Rows*f.Dim {
			t.Fatal("wrong vector count")
		}
		start := time.Now()
		if err = Transform(ctx, v, f.Dim, f.Providers); err != nil {
			t.Fatal(err)
		}
		var delta float64
		if len(f.V2Head) == 0 || len(f.V2Head) > len(v) {
			t.Fatal("invalid V2 comparison sample")
		}
		for i, w := range f.V2Head {
			delta = max(delta, math.Abs(float64(v[i]-w)))
		}
		t.Logf("N=%d dimensions=%d cores=%d transform_seconds=%.4f v2_head_max_abs=%g", f.Rows, f.Dim, runtime.GOMAXPROCS(0), time.Since(start).Seconds(), delta)
		if delta > 0.0005 {
			t.Errorf("V2 mismatch: %g", delta)
		}
		start = time.Now()
		edges, err = Graph(ctx, v, f.Dim)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("knn_seconds=%.4f edges=%d", time.Since(start).Seconds(), len(edges))
	}
	start := time.Now()
	levels, err := hierarchyWithBudget(ctx, f.Rows, edges, f.Targets, benchNumber(t, "MINERVA_HEAP_LEIDEN_BUDGET", 8))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("hierarchy_seconds=%.4f", time.Since(start).Seconds())
	byPoint := integers(f.Rows)
	for i, l := range levels {
		if len(f.Gold[i]) != f.Rows {
			t.Fatal("wrong golden label count")
		}
		for j, id := range byPoint {
			byPoint[j] = l.Membership[id]
		}
		score := nmi(byPoint, f.Gold[i])
		t.Logf("L%d nodes=%d reference=%d NMI=%.6f resolution=%.7g trials=%d", i+1, l.Count, f.Counts[i], score, l.Resolution, l.Trials)
		if math.Abs(float64(l.Count-f.Counts[i])) > .05*float64(f.Counts[i]) || score < .8 {
			t.Errorf("L%d misses size/NMI gate", i+1)
		}
		got, want := purity(byPoint, f.Project), purity(f.Gold[i], f.Project)
		t.Logf("L%d labeled=%d project_purity=%.6f reference=%.6f", i+1, labeled, got, want)
		if labeled == 0 || got+0.02 < want {
			t.Errorf("L%d misses project purity gate", i+1)
		}

	}
}

func TestKNNStableTiesAndCancellation(t *testing.T) {
	v := make([]float32, 18)
	for i := range v {
		v[i] = 1
	}
	edges, err := Graph(context.Background(), v, 1)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(edges, func(e Edge) bool { return e.From == e.To || e.From >= 15 }) {
		t.Fatal("unstable ties or self edge")
	}
	tiled, err := graphWithTiles(context.Background(), v, 1, 7, 5)
	if err != nil || !slices.Equal(tiled, edges) {
		t.Fatalf("ties across partial tiles: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = Graph(ctx, v, 1); err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
	if math.Abs(nmi([]int{1, 1, 3, 3}, []int{4, 4, 0, 0})-1) > 1e-12 {
		t.Fatal("NMI depends on cluster names")
	}
}

func TestKNNKeepsBestAcrossPartialTiles(t *testing.T) {
	const dim = 32
	v := make([]float32, 79*dim)
	// Integer coordinates keep the dot products exact across BLAS tile shapes.
	for i := range v {
		v[i] = float32((i*13+i/dim*7+i%11)%31 - 15)
	}
	want, err := Graph(context.Background(), v, dim)
	if err != nil {
		t.Fatal(err)
	}
	got, err := graphWithTiles(context.Background(), v, dim, 13, 37)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("top-15 changed across partial tiles: %v", err)
	}
}
