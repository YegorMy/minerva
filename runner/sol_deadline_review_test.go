package runner_test

import (
	"context"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
)

func TestSolDeadlineDoesNotTurnConfirmedPostDispatchFailureIntoCancellation(t *testing.T) {
	b := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
		<-ctx.Done()
		return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeHTTPStatus,
			Usage:       runner.Usage{ProviderRequests: p64(1), InputTokens: p64(3)},
			Diagnostics: runner.Diagnostics{HTTPStatus: 503, Detail: "non-2xx response"}}
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	res, err := runner.Run(ctx, b, baseReq())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status == runner.StatusCancelled {
		t.Fatalf("confirmed dispatched HTTP 503 became local cancellation: status=%s code=%s http=%d requests=%d", res.Status, res.ErrorCode, res.Diagnostics.HTTPStatus, *res.Usage.ProviderRequests)
	}
	if res.Payload != nil || res.Usage.InputTokens == nil || *res.Usage.InputTokens != 3 {
		t.Fatalf("lost accounting or applied payload: %+v", res)
	}
}

func TestDeadlineKeepsConfirmedFailureDiagnostics(t *testing.T) {
	b := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
		<-ctx.Done()
		return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeHTTPStatus,
			Usage:       runner.Usage{ProviderRequests: p64(1)},
			Diagnostics: runner.Diagnostics{HTTPStatus: 503, Detail: "non-2xx response"}}
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	res, _ := runner.Run(ctx, b, baseReq())
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeHTTPStatus || res.Diagnostics.HTTPStatus != 503 {
		t.Fatalf("%+v", res)
	}
}

func TestDeadlineCancelledWithRequestsIsUnknown(t *testing.T) {
	b := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
		<-ctx.Done()
		return runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled, Usage: runner.Usage{ProviderRequests: p64(1)}}
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if res, _ := runner.Run(ctx, b, baseReq()); res.Status != runner.StatusUnknown {
		t.Fatalf("%+v", res)
	}
	// malformed completion under a deadline is unknown, not cancelled
	m := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
		<-ctx.Done()
		return runner.Completion{Status: runner.StatusFailed, ErrorCode: "bogus"}
	}}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if res, _ := runner.Run(ctx2, m, baseReq()); res.Status != runner.StatusUnknown {
		t.Fatalf("%+v", res)
	}
}
