package anthropic_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

func TestCancelBeforeSend(t *testing.T) {
	f := okFake(t)
	b := newBackend(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := runCtx(t, ctx, b, request())
	if res.Status != runner.StatusCancelled || res.ErrorCode != runner.CodeCancelled || f.posts.Load() != 0 {
		t.Fatalf("%s/%s posts=%d", res.Status, res.ErrorCode, f.posts.Load())
	}
	if !eq(res.Usage.ProviderRequests, 0) {
		t.Fatalf("requests %v", res.Usage.ProviderRequests)
	}
	// the backend itself also refuses to send on a done context
	c := b.Generate(ctx, request())
	if c.Status != runner.StatusCancelled || !eq(c.Usage.ProviderRequests, 0) || c.Usage.Billing == nil || c.Usage.Billing.Certainty != runner.BillingFreeProven || c.Usage.Billing.Evidence != runner.EvidenceNoRequest {
		t.Fatalf("Generate on a done ctx: %+v", c)
	}
	if f.posts.Load() != 0 {
		t.Fatal("a request was sent")
	}
}

func blockUntilClientGone(entered chan<- struct{}) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}
}

func TestOwnerCancelAfterWrite(t *testing.T) {
	entered := make(chan struct{}, 1)
	f := newFake(t, blockUntilClientGone(entered))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-entered
		cancel()
	}()
	res := runCtx(t, ctx, newBackend(t, f), request())
	if res.Status != runner.StatusCancelled || res.ErrorCode != runner.CodeCancelled {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if res.Usage.ProviderRequests != nil {
		t.Fatalf("the request was dispatched: ProviderRequests must stay unknown, got %d", *res.Usage.ProviderRequests)
	}
	if certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceCancelledAfterSend {
		t.Fatalf("billing %+v: cancellation after send is not proof of zero cost", res.Usage.Billing)
	}
	if f.posts.Load() != 1 {
		t.Fatalf("posts %d", f.posts.Load())
	}
}

func TestDeadlineAfterWriteUnknown(t *testing.T) {
	entered := make(chan struct{}, 1)
	f := newFake(t, blockUntilClientGone(entered))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res := runCtx(t, ctx, newBackend(t, f), request())
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeUnknownOutcome {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if res.Usage.ProviderRequests != nil || certainty(res) != runner.BillingUncertain {
		t.Fatalf("requests=%v billing=%+v", res.Usage.ProviderRequests, res.Usage.Billing)
	}
}

// A confirmed HTTP error is not erased by a deadline that passes while its body is still arriving.
func TestHTTPErrorRacingDeadline(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.Header().Set("Content-Length", "100000")
		w.WriteHeader(500)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	res := runCtx(t, ctx, newBackend(t, f), request())
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeHTTPStatus || res.Diagnostics.HTTPStatus != 500 {
		t.Fatalf("%s/%s http=%d", res.Status, res.ErrorCode, res.Diagnostics.HTTPStatus)
	}
	if certainty(res) != runner.BillingUncertain {
		t.Fatalf("certainty %q", certainty(res))
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func cannedOK(r *http.Request) *http.Response {
	body := `{"type":"message","role":"assistant","model":"claude-haiku-5-5","content":[{"type":"text","text":"{\"ok\":true}"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

// R1: no hidden client deadline shorter than the caller's context (Runner's 120s applies only without a deadline).
func TestCallerDeadlineLongerThan120sNotShortened(t *testing.T) {
	var seen time.Time
	var ok bool
	hc := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		seen, ok = r.Context().Deadline()
		return cannedOK(r), nil
	})}
	b, err := anthropic.New(anthropic.Options{Profile: testProfile("http://127.0.0.1:9"), APIKey: dummyKey, HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	want := time.Now().Add(30 * time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), want)
	defer cancel()
	res := runCtx(t, ctx, b, request())
	if res.Status != runner.StatusOK {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if !ok || seen.Before(want.Add(-2*time.Second)) {
		t.Fatalf("transport saw deadline %v, caller gave %v", seen, want)
	}
}

func TestExplicitClientTimeoutApplies(t *testing.T) {
	var seen time.Time
	hc := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		seen, _ = r.Context().Deadline()
		return cannedOK(r), nil
	})}
	b, err := anthropic.New(anthropic.Options{Profile: testProfile("http://127.0.0.1:9"), APIKey: dummyKey, HTTPClient: hc, ClientTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if res := runCtx(t, ctx, b, request()); res.Status != runner.StatusOK {
		t.Fatal(res.Status)
	}
	if seen.IsZero() || time.Until(seen) > 6*time.Second {
		t.Fatalf("explicit timeout not applied: deadline in %v", time.Until(seen))
	}
}
