package anthropic_test

import (
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

func refusalBody(category any, out any, blocks ...obj) obj {
	u := obj{"input_tokens": 100, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
	if out != nil {
		u["output_tokens"] = out
	}
	body := message("refusal", u)
	if blocks == nil {
		blocks = []obj{}
	}
	body["content"] = blocks
	sd := obj{"type": "refusal", "explanation": poisonExplain}
	if category != "absent" {
		sd["category"] = category
	}
	if category != "no details" {
		body["stop_details"] = sd
	}
	return body
}

// R4: TestEarlyRefusalPredicateRaw - free only when the RAW response proves an early, free-category refusal.
func TestEarlyRefusalPredicateRaw(t *testing.T) {
	tests := []struct {
		name string
		body obj
		cert runner.BillingCertainty
		ev   string
	}{
		{"cyber early", refusalBody("cyber", 0), runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree},
		{"general_harms early", refusalBody("general_harms", 0), runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree},
		{"bio early billed", refusalBody("bio", 0), runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled},
		{"frontier_llm early billed", refusalBody("frontier_llm", 0), runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled},
		{"reasoning_extraction early billed", refusalBody("reasoning_extraction", 0), runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled},
		{"cyber with partial text", refusalBody("cyber", 12, text("partial answer")), runner.BillingChargeable, runner.EvidenceRefusalMidOutput},
		{"cyber output tokens without visible text", refusalBody("cyber", 12), runner.BillingChargeable, runner.EvidenceRefusalMidOutput},
		{"cyber text but zero output tokens", refusalBody("cyber", 0, text("partial")), runner.BillingUncertain, ""},
		{"cyber thinking text but zero output", refusalBody("cyber", 0, obj{"type": "thinking", "thinking": "hmm", "signature": "s"}), runner.BillingUncertain, ""},
		{"null category", refusalBody(nil, 0), runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory},
		{"absent category", refusalBody("absent", 0), runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory},
		{"no stop_details", refusalBody("no details", 0), runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory},
		{"new category", refusalBody("novel_category", 0), runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory},
		{"output tokens missing", refusalBody("cyber", nil), runner.BillingUncertain, runner.EvidenceUsageIncomplete},
	}
	for _, tc := range tests {
		f := newFake(t, replier(200, tc.body))
		res := run(t, newBackend(t, f))
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeRefusal || len(res.Payload) != 0 {
			t.Errorf("%s: %s/%s", tc.name, res.Status, res.ErrorCode)
		}
		if certainty(res) != tc.cert || (tc.ev != "" && evidence(res) != tc.ev) {
			t.Errorf("%s: billing %+v want %s/%s", tc.name, res.Usage.Billing, tc.cert, tc.ev)
		}
		if res.Usage.Billing != nil && res.Usage.Billing.Policy != anthropic.RefusalBillingPolicy {
			t.Errorf("%s: policy %q", tc.name, res.Usage.Billing.Policy)
		}
		if res.Usage.Billing != nil {
			if err := res.Usage.Billing.Validate(); err != nil {
				t.Errorf("%s: backend produced an invalid basis: %v", tc.name, err)
			}
		}
		if tc.name != "output tokens missing" && !eq(res.Usage.InputTokens, 100) {
			t.Errorf("%s: counters must stay known: %+v", tc.name, res.Usage)
		}
		if strings.Contains(res.Diagnostics.Detail, poisonExplain) || strings.Contains(res.Diagnostics.Detail, "cyber") {
			t.Errorf("%s: category/explanation in diagnostics: %q", tc.name, res.Diagnostics.Detail)
		}
		if f.posts.Load() != 1 {
			t.Errorf("%s: posts %d", tc.name, f.posts.Load())
		}
	}
}

func TestRefusalWithModelMismatchStaysUncertain(t *testing.T) {
	body := refusalBody("cyber", 0)
	body["model"] = "claude-sonnet-5-5"
	res := run(t, newBackend(t, newFake(t, replier(200, body))))
	if certainty(res) != runner.BillingUncertain || evidence(res) != runner.EvidenceModelMismatch {
		t.Fatalf("%+v", res.Usage.Billing)
	}
}

// A07 (backend half): a refusal is final for this Run. No fallback request member, no second POST.
func TestNoFallbackNoRetryOnRefusal(t *testing.T) {
	f := newFake(t, replier(200, refusalBody("bio", 0)))
	res := run(t, newBackend(t, f))
	if res.ErrorCode != runner.CodeRefusal || f.posts.Load() != 1 {
		t.Fatalf("%s posts=%d", res.ErrorCode, f.posts.Load())
	}
	if strings.Contains(string(f.last(t).Body), "fallback") {
		t.Fatal("request mentions fallbacks")
	}
	if res.Usage.AdapterAttempts != 1 || !eq(res.Usage.ProviderRequests, 1) {
		t.Fatalf("%+v", res.Usage)
	}
}
