package heap

import (
	"context"
	"encoding/binary"
	"os"
	"testing"
)

// Run with -benchtime=1x. Input is the private, normalized C8 sample: raw
// little-endian float32 rows, 1024 coordinates per row, without event text.
func BenchmarkKNN(b *testing.B) {
	path := os.Getenv("MINERVA_HEAP_KNN_FILE")
	if path == "" {
		b.Skip("set MINERVA_HEAP_KNN_FILE to a frozen 1024-dimensional sample")
	}
	f, err := os.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		b.Fatal(err)
	}
	const dim = 1024
	if st.Size()%(4*dim) != 0 {
		b.Fatal("partial vector row")
	}
	rows := int(st.Size() / (4 * dim))
	data := make([]float32, rows*dim)
	if err = binary.Read(f, binary.LittleEndian, data); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		if _, err := Graph(ctx, data, dim); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(rows), "rows")
}
