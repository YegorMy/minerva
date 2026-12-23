package anthropic_test

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

// A05: the raw response is bounded before any decoding.
func TestOversizedResponseBoundedBeforeDecode(t *testing.T) {
	var written atomic.Int64
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write([]byte(`{"type":"message","content":[{"type":"text","text":"`))
		chunk := make([]byte, 64<<10)
		for i := range chunk {
			chunk[i] = 'a'
		}
		for i := 0; i < 4096; i++ { // up to 256 MiB offered
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
		}
	})
	b := newBackend(t, f, func(o *anthropic.Options) { o.MaxResponseBytes = 4096 })
	res := run(t, b)
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeOutputTooLarge {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if got := written.Load(); got > 64<<20 {
		t.Fatalf("server wrote %d bytes: the client kept reading", got)
	}
	if certainty(res) != runner.BillingUncertain || !eq(res.Usage.ProviderRequests, 1) {
		t.Fatalf("%q %+v", certainty(res), res.Usage)
	}
}

// Invalid model JSON under a normal stop keeps usage; Run classifies the text.
func TestInvalidJSONKeepsUsage(t *testing.T) {
	body := message("end_turn", usage(100, 20, 0, 0), text(`{"ok":`))
	res := run(t, newBackend(t, newFake(t, replier(200, body))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedJSON {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if !eq(res.Usage.InputTokens, 100) || !eq(res.Usage.OutputTokens, 20) || certainty(res) != runner.BillingChargeable {
		t.Fatalf("%+v %q", res.Usage, certainty(res))
	}
	body = message("end_turn", usage(100, 20, 0, 0), text(`{"ok":"yes"}`))
	res = run(t, newBackend(t, newFake(t, replier(200, body))))
	if res.ErrorCode != runner.CodeSchemaViolation || !eq(res.Usage.OutputTokens, 20) {
		t.Fatalf("%s %+v", res.ErrorCode, res.Usage)
	}
}

func TestJoinedTextOverOutputCap(t *testing.T) {
	req := request()
	req.Limits.MaxOutputBytes = 16
	body := message("end_turn", usage(1, 1, 0, 0), text(`{"ok":true,"pad":"0123456789012345"}`))
	res := runCtx(t, t.Context(), newBackend(t, newFake(t, replier(200, body))), req)
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeOutputTooLarge {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
}
