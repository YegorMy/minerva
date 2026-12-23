package extract

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/runner"
)

func TestResumeAfterCancellationRetainsPriorWaits(t *testing.T) {
	e := setup(t, func(f *Freeze) { f.AttemptPolicy.MaxAttemptsPerTask = 4 })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	be := &fakeBackend{fn: func(n int, in string) runner.Completion {
		switch n {
		case 1, 3:
			return httpFail(429, "")
		case 2:
			cancel()
			return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeSchemaViolation, Usage: okUsage()}
		default:
			return smart(n, in)
		}
	}}
	o := e.opts(be)
	o.Concurrency = 1
	o.Backoff = []time.Duration{time.Millisecond, 3 * time.Millisecond}
	Run(ctx, o)
	if be.Calls() != 2 {
		t.Fatalf("expected pause after 429/cancel, got %d calls", be.Calls())
	}
	st, err := artifact.ReadJournal(e.runDir)
	if err != nil {
		t.Fatal(err)
	}
	ts := st.Tasks[st.Order[0]]
	if got := ts.Finished[ts.Started[1].AttemptID].Status; got != runner.StatusCancelled {
		t.Fatalf("unexpected pause outcome: %s", got)
	}
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(e.runDir, artifact.DiagName))
	if err != nil {
		t.Fatal(err)
	}
	lines, _, err := artifact.SplitLines(raw)
	if err != nil {
		t.Fatal(err)
	}
	var waits []int64
	for _, line := range lines {
		var row struct {
			Type   string `json:"type"`
			WaitMS int64  `json:"wait_ms"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatal(err)
		}
		if row.Type == "retry_backoff" {
			waits = append(waits, row.WaitMS)
		}
	}
	if len(waits) != 2 || waits[0] != 1 || waits[1] != 3 {
		t.Fatalf("429/cancel -> resume -> 429 must retain wait ordinal: got %v ms, want [1 3]", waits)
	}
}
