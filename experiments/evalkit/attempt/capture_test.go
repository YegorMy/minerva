package attempt_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/attempt"
	"github.com/YegorMy/minerva/runner"
)

type captureSource struct{}

func (captureSource) Profile() runner.Profile { return runner.Profile{Kind: "fake"} }
func (captureSource) Generate(_ context.Context, r runner.Request) runner.Completion {
	status := runner.StatusOK
	if r.Input == "failed" {
		status = runner.StatusFailed
	}
	return runner.Completion{Status: status, Content: []byte(r.Input)}
}
func TestCaptureBoundedCopiedConsumedAndConcurrent(t *testing.T) {
	c := &attempt.CaptureBackend{Backend: captureSource{}, MaxOutputBytes: 8}
	for _, input := range []string{"", "123456789", "failed"} {
		c.Generate(context.Background(), runner.Request{AttemptID: input, Input: input})
		if b := c.Take(input); b != nil {
			t.Fatal("captured inadmissible raw content")
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprint(i)
			comp := c.Generate(context.Background(), runner.Request{AttemptID: id, Input: id})
			comp.Content[0] = 'x'
			if got := string(c.Take(id)); got != id {
				t.Errorf("capture %s: %q", id, got)
			}
			if c.Take(id) != nil {
				t.Error("capture not consumed")
			}
		}(i)
	}
	wg.Wait()
}
