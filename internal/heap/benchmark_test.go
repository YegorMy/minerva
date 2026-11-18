package heap

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"testing"
)

func benchNumber(t testing.TB, key string, fallback int) int {
	t.Helper()
	s := os.Getenv(key)
	if s == "" {
		return fallback
	}
	value, err := strconv.Atoi(s)
	if err != nil || value < 1 {
		t.Fatalf("invalid %s", key)
	}
	return value
}

func readVectors(t testing.TB, path string, dim int) []float32 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if st.Size()%(4*int64(dim)) != 0 {
		t.Fatal("partial vector row")
	}
	data := make([]float32, st.Size()/4)
	for offset := 0; offset < len(data); offset += 1 << 18 {
		if err := binary.Read(f, binary.LittleEndian, data[offset:min(len(data), offset+(1<<18))]); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

// Serialize the ordered weighted graph so configurations can share a parity
// result only when every endpoint and weight is identical.
func saveGraph(t testing.TB, edges []Edge, path string) string {
	t.Helper()
	h := sha256.New()
	var w io.Writer = h
	if path != "" {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		out := bufio.NewWriter(f)
		defer func() {
			if err := out.Flush(); err != nil {
				t.Fatal(err)
			}
		}()
		w = io.MultiWriter(h, out)
	}
	var row [16]byte
	for _, e := range edges {
		binary.LittleEndian.PutUint32(row[:], uint32(e.From))
		binary.LittleEndian.PutUint32(row[4:], uint32(e.To))
		binary.LittleEndian.PutUint64(row[8:], math.Float64bits(e.Weight))
		if _, err := w.Write(row[:]); err != nil {
			t.Fatal(err)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Run with -benchtime=1x. The external file holds normalized frozen C8
// vectors with 1024 float32 coordinates per row. No event text is needed.
func BenchmarkKNN(b *testing.B) {
	path := os.Getenv("MINERVA_HEAP_KNN_FILE")
	if path == "" {
		b.Skip("set MINERVA_HEAP_KNN_FILE to a frozen sample")
	}
	const dim = 1024
	data := readVectors(b, path, dim)
	n := len(data) / dim
	if n <= neighbors {
		b.Fatal("not enough input rows for top-15")
	}
	rows := benchNumber(b, "MINERVA_HEAP_TILE_ROWS", min(256, max(1, (32<<20)/(n*4))))
	cols := benchNumber(b, "MINERVA_HEAP_TILE_COLS", n)
	ctx := context.Background()
	var edges []Edge
	b.ResetTimer()
	for range b.N {
		var err error
		edges, err = graphWithTiles(ctx, data, dim, rows, cols)
		if err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.Logf("graph_sha256=%s", saveGraph(b, edges, os.Getenv("MINERVA_HEAP_GRAPH_OUT")))
	b.ReportMetric(float64(n), "rows")
}
