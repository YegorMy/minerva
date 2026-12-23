package anthropic_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

// The tariff is pinned on the request (standard_only, global) and checked on the response.

func TestRequestPinsStandardTariff(t *testing.T) {
	f := okFake(t)
	if res := run(t, newBackend(t, f)); res.Status != runner.StatusOK {
		t.Fatal(res.Status)
	}
	m := decodeBody(t, f.last(t))
	if m["service_tier"] != "standard_only" || m["inference_geo"] != "global" {
		t.Fatalf("tariff pins: %v %v", m["service_tier"], m["inference_geo"])
	}
	if _, ok := m["speed"]; ok {
		t.Fatal("speed must not be sent")
	}
}

func withUsage(extra obj) obj {
	u := usage(10, 5, 0, 0)
	for k, v := range extra {
		u[k] = v
	}
	return u
}

func TestNonstandardTierIsUncertain(t *testing.T) {
	for name, extra := range map[string]obj{
		"priority": {"service_tier": "priority"},
		"batch":    {"service_tier": "batch"},
		"fast":     {"speed": "fast"},
		"unknown":  {"service_tier": "flex"},
		"null":     {"service_tier": nil},
		"number":   {"speed": 1},
		"both":     {"service_tier": "standard", "speed": "fast"},
	} {
		f := newFake(t, replier(200, message("end_turn", withUsage(extra))))
		res := run(t, newBackend(t, f))
		if certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceNonstandardTier {
			t.Errorf("%s: %v/%s", name, certainty(res), evidence(res))
		}
		if !eq(res.Usage.InputTokens, 10) || !eq(res.Usage.OutputTokens, 5) || !eq(res.Usage.ProviderRequests, 1) {
			t.Errorf("%s: counters not kept: %+v", name, res.Usage)
		}
		if err := res.Usage.Billing.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A refusal that would have been proven free is still uncertain under a non-standard tier.
func TestNonstandardTierOverridesRefusalFree(t *testing.T) {
	body := message("refusal", withUsage(obj{"service_tier": "priority"}))
	body["content"] = []obj{}
	body["usage"].(obj)["output_tokens"] = 0
	body["stop_details"] = obj{"type": "refusal", "category": "cyber"}
	f := newFake(t, replier(200, body))
	res := run(t, newBackend(t, f))
	if certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceNonstandardTier {
		t.Fatalf("%v/%s (status %s %s)", certainty(res), evidence(res), res.Status, res.ErrorCode)
	}
}

func TestStandardOrAbsentTierUnchanged(t *testing.T) {
	for name, extra := range map[string]obj{
		"absent":   {},
		"standard": {"service_tier": "standard", "speed": "standard"},
		"geo only": {"inference_geo": "global"},
	} {
		f := newFake(t, replier(200, message("end_turn", withUsage(extra))))
		res := run(t, newBackend(t, f))
		if res.Status != runner.StatusOK || certainty(res) != runner.BillingChargeable || evidence(res) != runner.EvidenceStopOK {
			t.Errorf("%s: %s %v/%s", name, res.Status, certainty(res), evidence(res))
		}
	}
}

// inference_geo is not a billing condition and a poisoned value never reaches the result.
func TestPoisonedInferenceGeoNeverReachesResult(t *testing.T) {
	const poison = "SECRET-GEO-POISON <script> sk-ant-0000"
	for _, geo := range []any{poison, strings.Repeat("a", 5000), "US", "us east", 5, nil, "us", "global"} {
		f := newFake(t, replier(200, message("end_turn", withUsage(obj{"inference_geo": geo}))))
		res := run(t, newBackend(t, f))
		if res.Status != runner.StatusOK || certainty(res) != runner.BillingChargeable {
			t.Errorf("geo %v changed billing: %s %v", geo, res.Status, certainty(res))
		}
		b, _ := json.Marshal(res)
		for _, bad := range []string{"SECRET-GEO", "<script>", "sk-ant", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"} {
			if strings.Contains(string(b), bad) {
				t.Errorf("geo %v leaked %q: %s", geo, bad, b)
			}
		}
	}
	_ = http.StatusOK
}
