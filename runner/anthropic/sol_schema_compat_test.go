package anthropic_test

import (
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

// Intended regression checks. No real API calls: the existing fixture uses httptest.
func TestSolExplicitOpenObjectsAreRefusedWithoutType(t *testing.T) {
	for name, schema := range map[string]string{
		"root":       `{"additionalProperties":true}`,
		"nested":     `{"type":"object","additionalProperties":false,"properties":{"payload":{"additionalProperties":true}}}`,
		"array_item": `{"type":"array","items":{"additionalProperties":true}}`,
	} {
		t.Run(name, func(t *testing.T) {
			// Schema-error reply models the provider's documented unsupported-keyword response.
			f := newFake(t, replier(400, obj{"type": "error", "error": obj{"type": "invalid_request_error", "message": "synthetic schema rejection"}}))
			req := request()
			req.Schema = []byte(schema)
			res := runCtx(t, t.Context(), newBackend(t, f), req)
			if f.posts.Load() != 0 || res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeUnsupported || certainty(res) != runner.BillingFreeProven || evidence(res) != runner.EvidenceNoRequest || !eq(res.Usage.ProviderRequests, 0) {
				t.Fatalf("known incompatible schema reached transport: posts=%d status=%s code=%s certainty=%s evidence=%s", f.posts.Load(), res.Status, res.ErrorCode, certainty(res), evidence(res))
			}
		})
	}
}

// This concerns the exported helper only: runner.Run already rejects malformed JSON.
func TestSolWireSchemaRejectsMalformedTrailingData(t *testing.T) {
	if out, err := anthropic.WireSchema([]byte(`{"type":"string"} garbage`)); err == nil {
		t.Fatalf("malformed suffix accepted: %s", out)
	}
}
