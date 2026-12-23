package anthropic_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

// A03: exactly one POST per Run, whatever the provider says.
func TestOnePostPer408_409_429_500(t *testing.T) {
	for _, code := range []int{408, 409, 429, 500, 502, 503, 529} {
		f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
			w.Header().Set("Retry-After", "0")
			w.Header().Set("X-Should-Retry", "true")
			reply(w, code, obj{"type": "error", "error": obj{"type": "overloaded_error", "message": "try again"}})
		})
		res := run(t, newBackend(t, f))
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeHTTPStatus || res.Diagnostics.HTTPStatus != code {
			t.Errorf("%d: %s/%s http=%d", code, res.Status, res.ErrorCode, res.Diagnostics.HTTPStatus)
		}
		if f.posts.Load() != 1 {
			t.Errorf("%d: %d posts", code, f.posts.Load())
		}
		if certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceHTTPErrorUnproven || !eq(res.Usage.ProviderRequests, 1) {
			t.Errorf("%d: billing %+v requests %v", code, res.Usage.Billing, res.Usage.ProviderRequests)
		}
		if res.Usage.InputTokens != nil || res.Usage.OutputTokens != nil {
			t.Errorf("%d: no usage was reported", code)
		}
	}
}

// R4: TestAll4xxUncertain - no HTTP error is ever proven free.
func TestAll4xxUncertain(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404, 413, 422} {
		f := newFake(t, replier(code, obj{"type": "error", "error": obj{"type": "invalid_request_error", "message": "bad"}}))
		res := run(t, newBackend(t, f))
		if res.ErrorCode != runner.CodeHTTPStatus || certainty(res) != runner.BillingUncertain {
			t.Errorf("%d: %s %q", code, res.ErrorCode, certainty(res))
		}
		if f.posts.Load() != 1 {
			t.Errorf("%d: %d posts", code, f.posts.Load())
		}
	}
}

func TestConnectionLossNoReplay(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	res := run(t, newBackend(t, f))
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeUnknownOutcome {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if f.posts.Load() != 1 {
		t.Fatalf("%d posts: the transport replayed", f.posts.Load())
	}
	if res.Usage.ProviderRequests != nil || certainty(res) != runner.BillingUncertain {
		t.Fatalf("requests=%v billing=%+v", res.Usage.ProviderRequests, res.Usage.Billing)
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var hits atomic.Int64
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer target.Close()
	for _, code := range []int{301, 302, 307, 308} {
		f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
			w.Header().Set("Location", target.URL+"/v1/messages")
			w.WriteHeader(code)
		})
		res := run(t, newBackend(t, f))
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeHTTPStatus || res.Diagnostics.HTTPStatus != code {
			t.Errorf("%d: %s/%s http=%d", code, res.Status, res.ErrorCode, res.Diagnostics.HTTPStatus)
		}
		if certainty(res) != runner.BillingUncertain {
			t.Errorf("%d: certainty %q", code, certainty(res))
		}
	}
	if hits.Load() != 0 || leaked.Load() {
		t.Fatalf("redirect followed: hits=%d credentials leaked=%v", hits.Load(), leaked.Load())
	}
}

// R4: a refused connection proves that no request byte left.
func TestConnectionRefusedIsUnsent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	ln.Close()
	b, err := anthropic.New(anthropic.Options{Profile: testProfile(base), APIKey: dummyKey})
	if err != nil {
		t.Fatal(err)
	}
	res := run(t, b)
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeTransport {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if !eq(res.Usage.ProviderRequests, 0) || certainty(res) != runner.BillingFreeProven || evidence(res) != runner.EvidenceNoRequest {
		t.Fatalf("requests=%v billing=%+v", res.Usage.ProviderRequests, res.Usage.Billing)
	}
	if res.Usage.InputTokens != nil || res.Usage.OutputTokens != nil {
		t.Fatal("no counters may be invented")
	}
	if strings.Contains(res.Diagnostics.Detail, "127.0.0.1") || strings.Contains(res.Diagnostics.Detail, dummyKey) {
		t.Fatalf("diagnostic leaks the endpoint: %q", res.Diagnostics.Detail)
	}
}

// R4: TestPartialWriteIsUnknown - once a connection exists the request may have left.
func TestPartialWriteIsUnknown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close() // accept and slam the door
		}
	}()
	b, err := anthropic.New(anthropic.Options{Profile: testProfile("http://" + ln.Addr().String()), APIKey: dummyKey})
	if err != nil {
		t.Fatal(err)
	}
	res := run(t, b)
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeUnknownOutcome {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if res.Usage.ProviderRequests != nil || certainty(res) != runner.BillingUncertain {
		t.Fatalf("requests=%v billing=%+v", res.Usage.ProviderRequests, res.Usage.Billing)
	}
	if accepted.Load() != 1 {
		t.Fatalf("%d connections: the request was replayed", accepted.Load())
	}
}
