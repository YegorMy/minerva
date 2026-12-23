package anthropic_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

// A04: the stop_reason table. Valid JSON text never rescues a non-ok stop.
func TestStopReasonTable(t *testing.T) {
	u := usage(100, 20, 0, 0)
	tests := []struct {
		name   string
		body   obj
		status runner.Status
		code   runner.ErrorCode
		cert   runner.BillingCertainty
	}{
		{"end_turn", message("end_turn", u), runner.StatusOK, "", runner.BillingChargeable},
		{"max_tokens with valid json", message("max_tokens", u), runner.StatusFailed, runner.CodeTruncated, runner.BillingChargeable},
		{"context window exceeded", message("model_context_window_exceeded", u), runner.StatusFailed, runner.CodeTruncated, runner.BillingChargeable},
		{"tool_use stop", message("tool_use", u, obj{"type": "tool_use", "id": "t", "name": "x", "input": obj{}}), runner.StatusFailed, runner.CodeToolCall, runner.BillingChargeable},
		{"pause_turn", message("pause_turn", u), runner.StatusFailed, runner.CodeMalformedResponse, runner.BillingChargeable},
		{"stop_sequence", message("stop_sequence", u), runner.StatusFailed, runner.CodeMalformedResponse, runner.BillingChargeable},
		{"unknown stop", message("something_new", u), runner.StatusFailed, runner.CodeMalformedResponse, runner.BillingChargeable},
		{"null stop", message(nil, u), runner.StatusFailed, runner.CodeMalformedResponse, runner.BillingChargeable},
	}
	for _, tc := range tests {
		f := newFake(t, replier(200, tc.body))
		res := run(t, newBackend(t, f))
		if res.Status != tc.status || res.ErrorCode != tc.code {
			t.Errorf("%s: %s/%s want %s/%s", tc.name, res.Status, res.ErrorCode, tc.status, tc.code)
		}
		if tc.status != runner.StatusOK && len(res.Payload) != 0 {
			t.Errorf("%s: non-ok result carries a payload", tc.name)
		}
		if certainty(res) != tc.cert {
			t.Errorf("%s: certainty %q want %q", tc.name, certainty(res), tc.cert)
		}
		if !eq(res.Usage.InputTokens, 100) || !eq(res.Usage.OutputTokens, 20) {
			t.Errorf("%s: usage lost: %+v", tc.name, res.Usage)
		}
		if f.posts.Load() != 1 {
			t.Errorf("%s: posts %d", tc.name, f.posts.Load())
		}
	}
}

func TestMissingStopReasonKeyIsMalformed(t *testing.T) {
	body := message("end_turn", usage(1, 1, 0, 0))
	delete(body, "stop_reason")
	res := run(t, newBackend(t, newFake(t, replier(200, body))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
}

func TestThinkingPlusTextJoin(t *testing.T) {
	body := message("end_turn", usage(10, 30, 0, 0),
		obj{"type": "thinking", "thinking": "SECRET-THINKING-TEXT", "signature": "SIG-ABCDEF"},
		text(`{"ok"`), text(`:true}`))
	res := run(t, newBackend(t, newFake(t, replier(200, body))))
	if res.Status != runner.StatusOK || string(res.Payload) != `{"ok":true}` {
		t.Fatalf("%s/%s payload=%s", res.Status, res.ErrorCode, res.Payload)
	}
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "SECRET-THINKING-TEXT") || strings.Contains(string(b), "SIG-ABCDEF") {
		t.Fatal("thinking content leaked into the result")
	}
	// redacted thinking is dropped as well
	body = message("end_turn", usage(10, 30, 0, 0), obj{"type": "redacted_thinking", "data": "OPAQUE"}, text(`{"ok":true}`))
	res = run(t, newBackend(t, newFake(t, replier(200, body))))
	if res.Status != runner.StatusOK {
		t.Fatalf("redacted thinking: %s/%s", res.Status, res.ErrorCode)
	}
}

func TestToolAndFallbackMarkers(t *testing.T) {
	full := usage(100, 20, 0, 0)
	// a tool block under end_turn is still a tool call
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", full, obj{"type": "tool_use", "id": "t", "name": "x", "input": obj{}}, text(`{"ok":true}`))))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeToolCall {
		t.Fatalf("tool under end_turn: %s/%s", res.Status, res.ErrorCode)
	}
	// server tool block
	res = run(t, newBackend(t, newFake(t, replier(200, message("end_turn", full, obj{"type": "server_tool_use", "id": "t", "name": "x", "input": obj{}})))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeToolCall {
		t.Fatalf("server tool: %s/%s", res.Status, res.ErrorCode)
	}
	// unknown block type
	res = run(t, newBackend(t, newFake(t, replier(200, message("end_turn", full, obj{"type": "brand_new_block"})))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse {
		t.Fatalf("unknown block: %s/%s", res.Status, res.ErrorCode)
	}
	// fallback content block: counters are complete but the tariff of the requested model does not apply
	res = run(t, newBackend(t, newFake(t, replier(200, message("end_turn", full, obj{"type": "fallback", "from": obj{"model": "a"}, "to": obj{"model": "b"}}, text(`{"ok":true}`))))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse || certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceFallbackMarker {
		t.Fatalf("fallback block: %s/%s %q/%q", res.Status, res.ErrorCode, certainty(res), evidence(res))
	}
	if !eq(res.Usage.InputTokens, 100) {
		t.Fatalf("counters must stay known: %+v", res.Usage)
	}
}

// R4: TestFallbackMarkerFullUsageUncertain - fallback iteration entry in usage.
func TestFallbackMarkerFullUsageUncertain(t *testing.T) {
	u := usage(100, 20, 0, 0)
	u["iterations"] = []obj{{"type": "message", "input_tokens": 50, "output_tokens": 10}, {"type": "fallback_message", "input_tokens": 50, "output_tokens": 10}}
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceFallbackMarker || !eq(res.Usage.OutputTokens, 20) {
		t.Fatalf("%q/%q %+v", certainty(res), evidence(res), res.Usage)
	}
}

func TestReturnedModelMismatch(t *testing.T) {
	body := message("end_turn", usage(100, 20, 0, 0))
	body["model"] = "claude-opus-5-5"
	res := run(t, newBackend(t, newFake(t, replier(200, body))))
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
	if certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceModelMismatch {
		t.Fatalf("%q/%q", certainty(res), evidence(res))
	}
	if res.Backend.ActualModel != "claude-opus-5-5" || res.Backend.RequestedModel != "claude-haiku-5-5" || !eq(res.Usage.InputTokens, 100) {
		t.Fatalf("identity/usage: %+v %+v", res.Backend, res.Usage)
	}
	// a pinned ModelRevision equal to the returned model is accepted and recorded
	body["model"] = "claude-haiku-5-5-20261101"
	res = run(t, newBackend(t, newFake(t, replier(200, body)), func(o *anthropic.Options) { o.Profile.ModelRevision = "claude-haiku-5-5-20261101" }))
	if res.Status != runner.StatusOK || res.Backend.ActualModel != "claude-haiku-5-5-20261101" {
		t.Fatalf("%s/%s actual=%q", res.Status, res.ErrorCode, res.Backend.ActualModel)
	}
}

func TestEnvelopeShapeIsChecked(t *testing.T) {
	for name, body := range map[string]string{
		"not an object":    `[]`,
		"duplicate key":    `{"type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":"end_turn","stop_reason":"max_tokens","usage":{"input_tokens":1,"output_tokens":1}}`,
		"wrong type":       `{"type":"error","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		"content not list": `{"type":"message","role":"assistant","model":"claude-haiku-5-5","content":"x","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		"empty":            ``,
	} {
		f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ []byte) { w.WriteHeader(200); w.Write([]byte(body)) })
		res := run(t, newBackend(t, f))
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse {
			t.Errorf("%s: %s/%s", name, res.Status, res.ErrorCode)
		}
		if f.posts.Load() != 1 {
			t.Errorf("%s: posts %d", name, f.posts.Load())
		}
	}
}
