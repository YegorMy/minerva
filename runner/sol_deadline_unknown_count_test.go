package runner_test

import (
	"context"
	"github.com/YegorMy/minerva/runner"
	"testing"
	"time"
)

func TestSolDeadlineUnknownRequestCountIsNotZero(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count *int64
		want  runner.Status
	}{
		{"unknown", nil, runner.StatusUnknown}, {"negative", p64(-1), runner.StatusUnknown},
		{"zero", p64(0), runner.StatusCancelled}, {"one", p64(1), runner.StatusUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
				<-ctx.Done()
				return runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled, Usage: runner.Usage{ProviderRequests: tc.count}}
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			res, err := runner.Run(ctx, b, baseReq())
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.want {
				t.Fatalf("status=%s want=%s provider_requests=%v", res.Status, tc.want, res.Usage.ProviderRequests)
			}
		})
	}
}
