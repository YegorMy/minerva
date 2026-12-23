package anthropic_test

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

func TestSolDeltaRegisteredTransportCannotProveFree(t *testing.T) {
	f := okFake(t)
	stock := &http.Transport{}
	t.Cleanup(stock.CloseIdleConnections)
	stock.RegisterProtocol("http", rtFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r.Clone(context.Background()))
		if err != nil {
			return nil, err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, io.ErrUnexpectedEOF
	}))
	b := newBackend(t, f, func(o *anthropic.Options) { o.HTTPClient = &http.Client{Transport: stock} })
	res := run(t, b)
	if f.posts.Load() != 1 {
		t.Fatalf("setup: posts=%d", f.posts.Load())
	}
	if res.Status != runner.StatusUnknown || certainty(res) != runner.BillingUncertain || eq(res.Usage.ProviderRequests, 0) {
		var requests any = "unknown"
		if res.Usage.ProviderRequests != nil {
			requests = *res.Usage.ProviderRequests
		}
		t.Errorf("server received one POST: status=%s/%s billing=%s requests=%v", res.Status, res.ErrorCode, certainty(res), requests)
	}
}

func TestSolDeltaContradictoryPartialTTLStaysUnknown(t *testing.T) {
	for _, field := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
		t.Run(field, func(t *testing.T) {
			u := usage(10, 7, 0, 0)
			u["cache_creation"] = obj{field: 7} // a reported subset exceeds the total of zero
			res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
			if certainty(res) != runner.BillingUncertain || res.Status == runner.StatusOK || res.Usage.CacheWrite1hTokens != nil {
				var h any = "unknown"
				if res.Usage.CacheWrite1hTokens != nil {
					h = *res.Usage.CacheWrite1hTokens
				}
				t.Errorf("contradictory TTL accepted: status=%s billing=%s write1h=%v", res.Status, certainty(res), h)
			}
			if !eq(res.Usage.InputTokens, 10) || !eq(res.Usage.OutputTokens, 7) || !eq(res.Usage.CacheWriteTokens, 0) {
				t.Errorf("known independent counters lost: %+v", res.Usage)
			}
		})
	}
}

func TestSolDeltaUnrecognizedBlocksCannotProveEarlyFree(t *testing.T) {
	for name, blk := range map[string]obj{
		"unknown block":               {"type": "future_thinking", "text": "synthetic partial output"},
		"redacted block missing data": {"type": "redacted_thinking"},
	} {
		t.Run(name, func(t *testing.T) {
			res := run(t, newBackend(t, newFake(t, replier(200, refusalBody("cyber", 0, blk)))))
			if certainty(res) != runner.BillingUncertain {
				t.Errorf("unproven raw block stage accepted: %s/%s billing=%s/%s", res.Status, res.ErrorCode, certainty(res), evidence(res))
			}
		})
	}
}
