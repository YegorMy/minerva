package anthropic_test

import (
	"github.com/YegorMy/minerva/runner/anthropic"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

// R4: every present block member is type-checked; none of these may be ok or prove a free refusal.
func TestMalformedBlockVariants(t *testing.T) {
	bad := []obj{
		{"type": "text"},
		{"type": "text", "text": nil},
		{"type": "text", "text": 7},
		{"type": "thinking", "thinking": nil},
		{"type": "thinking", "thinking": "", "signature": 5},
		{"type": "redacted_thinking", "data": []int{1}},
	}
	for i, blk := range bad {
		res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", usage(10, 7, 0, 0), blk, text(`{"ok":true}`))))))
		if res.Status == runner.StatusOK || res.ErrorCode != runner.CodeMalformedResponse || !eq(res.Usage.OutputTokens, 7) || certainty(res) != runner.BillingUncertain {
			t.Errorf("case %d: %s/%s %q", i, res.Status, res.ErrorCode, certainty(res))
		}
		res = run(t, newBackend(t, newFake(t, replier(200, refusalBody("cyber", 0, blk)))))
		if certainty(res) == runner.BillingFreeProven {
			t.Errorf("case %d: malformed block proved a free refusal", i)
		}
	}
	// the real omitted-thinking shape stays valid
	ok := message("end_turn", usage(10, 7, 0, 0), obj{"type": "thinking", "thinking": "", "signature": "sig"}, text(`{"ok":true}`))
	if res := run(t, newBackend(t, newFake(t, replier(200, ok)))); res.Status != runner.StatusOK {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
}

// R1: no trace-context header leaves the process either.
func TestNoTraceContextHeaders(t *testing.T) {
	f := okFake(t)
	run(t, newBackend(t, f))
	for _, h := range []string{"Traceparent", "Tracestate", "Baggage"} {
		if f.last(t).Header.Get(h) != "" {
			t.Errorf("%s sent", h)
		}
	}
}

// D2/D3: consistent partial splits stay known; incomplete known blocks never prove a free refusal.
func TestPartialTTLConsistentAndIncompleteBlocks(t *testing.T) {
	u := usage(10, 7, 0, 9)
	u["cache_creation"] = obj{"ephemeral_1h_input_tokens": 4}
	res := run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
	if res.Status != runner.StatusOK || !eq(res.Usage.CacheWrite1hTokens, 4) {
		t.Fatalf("%s %+v", res.Status, res.Usage)
	}
	u["cache_creation"] = obj{"ephemeral_1h_input_tokens": 10}
	res = run(t, newBackend(t, newFake(t, replier(200, message("end_turn", u)))))
	if res.Status == runner.StatusOK || res.Usage.CacheWrite1hTokens != nil || !eq(res.Usage.OutputTokens, 7) {
		t.Fatalf("subset above total: %s %+v", res.Status, res.Usage)
	}
	for _, blk := range []obj{{"type": "thinking", "thinking": ""}, {"type": "thinking", "signature": "s"}} {
		res = run(t, newBackend(t, newFake(t, replier(200, refusalBody("cyber", 0, blk)))))
		if certainty(res) == runner.BillingFreeProven {
			t.Errorf("incomplete thinking block %v proved free", blk)
		}
	}
}

// N1: anything after the schema value is refused, not ignored.
func TestWireSchemaRefusesTrailingBytes(t *testing.T) {
	for _, in := range []string{`{"type":"string"} garbage`, `{"type":"string"} {}`, `{"type":"string"}x`} {
		if out, err := anthropic.WireSchema([]byte(in)); err == nil {
			t.Errorf("%q accepted: %s", in, out)
		}
	}
	if _, err := anthropic.WireSchema([]byte(" {\"type\":\"string\"}\n")); err != nil {
		t.Errorf("surrounding whitespace is fine: %v", err)
	}
}
