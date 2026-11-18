package heap

import (
	"context"
	"encoding/binary"
	"encoding/json"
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
	if len(f.Providers) != f.Rows || f.Rows <= neighbors || f.Dim <= 10 {
		t.Fatal("invalid fixture shape")
	}
	file, err := os.Open(filepath.Join(dir, "raw.f32"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	v := make([]float32, f.Rows*f.Dim)
	if err = binary.Read(file, binary.LittleEndian, v); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	start := time.Now()
	if err = Transform(ctx, v, f.Dim, f.Providers); err != nil {
		t.Fatal(err)
	}
	var delta float64
	for i, w := range f.V2Head {
		delta = max(delta, math.Abs(float64(v[i]-w)))
	}
	t.Logf("N=%d dimensions=%d cores=%d transform_seconds=%.4f v2_head_max_abs=%g", f.Rows, f.Dim, runtime.GOMAXPROCS(0), time.Since(start).Seconds(), delta)
	if delta > 0.0005 {
		t.Errorf("V2 mismatch: %g", delta)
	}
	start = time.Now()
	edges, err := Graph(ctx, v, f.Dim)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("knn_seconds=%.4f edges=%d", time.Since(start).Seconds(), len(edges))
	start = time.Now()
	levels, err := Hierarchy(ctx, f.Rows, edges, f.Targets)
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
		t.Logf("L%d nodes=%d reference=%d NMI=%.6f resolution=%.7g", i+1, l.Count, f.Counts[i], score, l.Resolution)
		if math.Abs(float64(l.Count-f.Counts[i])) > .05*float64(f.Counts[i]) || score < .8 {
			t.Errorf("L%d misses size/NMI gate", i+1)
		}
		if len(f.Project) != f.Rows {
			t.Fatal("expected a frozen project label (zero for unknown) for each fixture point")
		}
		labeled := 0
		for _, project := range f.Project {
			if project != 0 {
				labeled++
			}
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
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = Graph(ctx, v, 1); err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
	if math.Abs(nmi([]int{1, 1, 3, 3}, []int{4, 4, 0, 0})-1) > 1e-12 {
		t.Fatal("NMI depends on cluster names")
	}
}
