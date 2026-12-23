package anthropic_test

import (
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestSolTransportWithoutTraceCannotProveFree(t *testing.T) {
	f := okFake(t)
	// A permitted custom transport forwards a real local request without propagating
	// httptrace, then loses its response. A missing GotConn event is not proof of no send.
	hc := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r.Clone(context.Background()))
		if err != nil {
			return nil, err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, io.ErrUnexpectedEOF
	})}
	b := newBackend(t, f, func(o *anthropic.Options) { o.HTTPClient = hc })
	res := run(t, b)
	if f.posts.Load() != 1 {
		t.Fatalf("setup: posts=%d", f.posts.Load())
	}
	if res.Status != runner.StatusUnknown || certainty(res) != runner.BillingUncertain || eq(res.Usage.ProviderRequests, 0) {
		t.Errorf("server received one POST but status=%s/%s billing=%s requests=%v", res.Status, res.ErrorCode, certainty(res), res.Usage.ProviderRequests)
	}
}

func TestSolKeepIndependentReportedUsage(t *testing.T) {
	t.Run("bad input preserves output", func(t *testing.T) {
		u := usage(10, 7, 0, 0)
		u["input_tokens"] = nil
		res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
		if !eq(res.Usage.OutputTokens, 7) {
			t.Errorf("reported output=7 lost: %+v", res.Usage)
		}
	})
	t.Run("bad output preserves input", func(t *testing.T) {
		u := usage(10, 7, 4, 0)
		u["output_tokens"] = nil
		res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
		if !eq(res.Usage.InputTokens, 14) || !eq(res.Usage.CacheReadTokens, 4) {
			t.Errorf("reported prompt lost: %+v", res.Usage)
		}
	})
	t.Run("bad envelope preserves counters", func(t *testing.T) {
		body := message("end_turn", usage(10, 7, 0, 0))
		body["content"] = "bad"
		res := run(t, newBackend(t, newFake(t, replier(200, body))))
		if !eq(res.Usage.InputTokens, 10) || !eq(res.Usage.OutputTokens, 7) {
			t.Errorf("independent usage lost: %+v", res.Usage)
		}
	})
}

func TestSolMalformedBlocksAreNotAcceptedOrProvenFree(t *testing.T) {
	t.Run("null text alongside valid text", func(t *testing.T) {
		body := message("end_turn", usage(10, 7, 0, 0), obj{"type": "text", "text": nil}, text(`{"ok":true}`))
		res := run(t, newBackend(t, newFake(t, replier(200, body))))
		if res.Status == runner.StatusOK {
			t.Errorf("malformed text accepted: %s", res.Payload)
		}
	})
	t.Run("malformed thinking cannot prove early free", func(t *testing.T) {
		body := refusalBody("cyber", 0, obj{"type": "thinking", "thinking": 42, "signature": "s"})
		res := run(t, newBackend(t, newFake(t, replier(200, body))))
		if certainty(res) != runner.BillingUncertain {
			t.Errorf("malformed raw proof billed as %s/%s", certainty(res), evidence(res))
		}
	})
}

type solRecordingSpan struct {
	trace.Span
	mu    sync.Mutex
	attrs []attribute.KeyValue
}

func (s *solRecordingSpan) IsRecording() bool { return true }
func (s *solRecordingSpan) SetAttributes(a ...attribute.KeyValue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attrs = append(s.attrs, a...)
}

type solTracer struct {
	trace.Tracer
	s *solRecordingSpan
}

func (t solTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	cfg := trace.NewSpanStartConfig(opts...)
	t.s.SetAttributes(cfg.Attributes()...)
	return trace.ContextWithSpan(ctx, t.s), t.s
}

type solProvider struct {
	trace.TracerProvider
	s *solRecordingSpan
}

func (p solProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return solTracer{Tracer: p.TracerProvider.Tracer(name, opts...), s: p.s}
}

func TestSolAmbientOTelCannotCaptureContent(t *testing.T) {
	np := noop.NewTracerProvider()
	_, ns := np.Tracer("sol-review").Start(context.Background(), "noop")
	s := &solRecordingSpan{Span: ns}
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(solProvider{TracerProvider: np, s: s})
	t.Cleanup(func() { otel.SetTracerProvider(old) })
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY", "true")
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY_TRACES_CONTENT_MODE", "content")
	f := okFake(t)
	req := request()
	req.Input = "SOL-SYNTHETIC-PRIVATE-PROMPT"
	req.Instructions = "SOL-SYNTHETIC-PRIVATE-SYSTEM"
	res := runCtx(t, t.Context(), newBackend(t, f), req)
	if res.Status != runner.StatusOK {
		t.Fatalf("setup: %s/%s", res.Status, res.ErrorCode)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.attrs {
		if strings.Contains(a.Value.Emit(), "SOL-SYNTHETIC-PRIVATE-") {
			t.Errorf("ambient telemetry captured private content in attribute %s", a.Key)
		}
	}
}

func TestSolNativeSchemaNumbersKeepTheirValue(t *testing.T) {
	for _, n := range []string{"9007199254740993.0", "1e-400"} {
		t.Run(n, func(t *testing.T) {
			f := okFake(t)
			req := request()
			req.Schema = []byte(`{"type":"object","properties":{"n":{"type":"number","enum":[` + n + `]}},"additionalProperties":false}`)
			_ = runCtx(t, t.Context(), newBackend(t, f), req)
			if f.posts.Load() == 0 {
				return
			} // explicit local refusal is preferable to changing the schema
			var body struct {
				OutputConfig struct {
					Format struct {
						Schema struct {
							Properties map[string]struct {
								Enum []json.Number `json:"enum"`
							} `json:"properties"`
						} `json:"schema"`
					} `json:"format"`
				} `json:"output_config"`
			}
			if err := json.Unmarshal(f.last(t).Body, &body); err != nil {
				t.Fatal(err)
			}
			got := body.OutputConfig.Format.Schema.Properties["n"].Enum[0].String()
			wantRat, _ := new(big.Rat).SetString(n)
			gotRat, ok := new(big.Rat).SetString(got)
			if !ok || wantRat.Cmp(gotRat) != 0 {
				t.Errorf("schema enum changed on wire: %s -> %s", n, got)
			}
		})
	}
}
