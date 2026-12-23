package source_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/source"
)

func progressFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	var body strings.Builder
	for i := range 1025 {
		fmt.Fprintf(&body, "{\"type\":\"user\",\"uuid\":\"u%d\",\"sessionId\":\"session\",\"message\":{\"role\":\"user\",\"content\":\"private-marker-not-progress\"}}\r\n", i)
	}
	if err := os.WriteFile(path, []byte(body.String()), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMeasuredCaptureAndInspectionProgress(t *testing.T) {
	path := progressFixture(t)
	var updates []source.Progress
	ctx := source.WithProgress(context.Background(), func(p source.Progress) { updates = append(updates, p) })
	snapshot, cleanup, err := source.Capture(ctx, path, "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := source.Inspect(ctx, claude.New(), snapshot); err != nil {
		t.Fatal(err)
	}
	phases := map[source.Phase]bool{}
	var lastCapture, lastInspection source.Progress
	inFileUpdate := false
	for _, p := range updates {
		phases[p.Phase] = true
		if strings.Contains(fmt.Sprint(p), "private-marker-not-progress") {
			t.Fatal("progress exposed transcript content")
		}
		if p.FilesTotal > 0 && p.FilesDone > p.FilesTotal {
			t.Fatalf("invented file completion: %+v", p)
		}
		if p.BytesTotal > 0 && p.BytesDone > p.BytesTotal {
			t.Fatalf("invented byte completion: %+v", p)
		}
		if p.Phase == source.Capturing {
			lastCapture = p
		}
		if p.Phase == source.Inspecting {
			lastInspection = p
			if p.Records >= 256 && p.FilesDone == 0 {
				inFileUpdate = true
			}
		}
	}
	for _, phase := range []source.Phase{source.Discovering, source.Capturing, source.Inspecting} {
		if !phases[phase] {
			t.Fatalf("missing phase %s", phase)
		}
	}
	if lastCapture.FilesDone != 1 || lastCapture.BytesDone != snapshot.Files[0].Size {
		t.Fatalf("capture counts: %+v", lastCapture)
	}
	if !inFileUpdate || lastInspection.Records != 1025 || lastInspection.FilesDone != 1 || lastInspection.BytesDone != snapshot.Files[0].Size {
		t.Fatalf("inspection counts: %+v", lastInspection)
	}
}

func TestInspectionCanCancelWithinSingleLargeFile(t *testing.T) {
	snapshot, cleanup, err := source.Capture(context.Background(), progressFixture(t), "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = source.WithProgress(ctx, func(p source.Progress) {
		if p.Phase == source.Inspecting && p.Records >= 256 {
			cancel()
		}
	})
	if _, err := source.Inspect(ctx, claude.New(), snapshot); !errors.Is(err, context.Canceled) {
		t.Fatalf("inspection ignored cancellation: %v", err)
	}
}

func TestJSONLBytesReadIncludesOriginalTerminators(t *testing.T) {
	first := "{\"a\":1}\r\n"
	rest := "\r\n{\"b\":2}"
	r := source.NewJSONLReader(strings.NewReader(first + rest))
	if _, _, err := r.Next(); err != nil || r.BytesRead() != int64(len(first)) {
		t.Fatalf("first offset=%d err=%v", r.BytesRead(), err)
	}
	for {
		_, _, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if r.BytesRead() != int64(len(first+rest)) {
		t.Fatalf("final offset=%d", r.BytesRead())
	}
}

type cancellingReader struct {
	cancel context.CancelFunc
	reader io.Reader
}

func (r *cancellingReader) Read(b []byte) (int, error) {
	n, err := r.reader.Read(b)
	r.cancel()
	return n, err
}

func TestJSONLCancellationWithinRecord(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := source.NewJSONLReader(&cancellingReader{cancel: cancel, reader: strings.NewReader(strings.Repeat("x", 256<<10))})
	if _, _, err := r.NextContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("read did not stop between chunks: %v", err)
	}
}
