package attempt

import (
	"context"
	"sync"

	"github.com/YegorMy/minerva/runner"
)

// CaptureBackend retains a bounded copy of an OK backend completion, before Runner
// schema validation. A judge adapter may parse it when only an explanation is defective.
// This helper makes no classification or retry decisions. Take consumes each capture.
type CaptureBackend struct {
	runner.Backend
	MaxOutputBytes int
	m              sync.Map
}

func (c *CaptureBackend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	comp := c.Backend.Generate(ctx, req)
	if comp.Status == runner.StatusOK && len(comp.Content) > 0 && len(comp.Content) <= c.MaxOutputBytes {
		c.m.Store(req.AttemptID, append([]byte(nil), comp.Content...))
	}
	return comp
}

func (c *CaptureBackend) Take(attemptID string) []byte {
	v, ok := c.m.LoadAndDelete(attemptID)
	if !ok {
		return nil
	}
	return v.([]byte)
}
