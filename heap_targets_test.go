package minerva

import "testing"

func TestHeapTargetsScaleWithCorpus(t *testing.T) {
	for n, want := range map[int][4]int{10000: {556, 164, 19, 2}, 176489: {9805, 2884, 328, 31}, 360000: {20000, 5882, 668, 64}} {
		if got := heapTargets(n); got != want {
			t.Fatalf("N=%d: %v, want %v", n, got, want)
		}
	}
}
