package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

// R2: legacy JSON is byte-for-byte what it was before billing existed.
func TestLegacyJSONGolden(t *testing.T) {
	one, two := int64(1), int64(2)
	u := runner.Usage{AdapterAttempts: 1, ProviderRequests: &one, InputTokens: &two, OutputTokens: &one, Cost: runner.Cost{Source: runner.CostUnknown}}
	wantUsage := `{"adapter_attempts":1,"provider_requests":1,"input_tokens":2,"output_tokens":1,"cache_read_tokens":null,"cache_write_tokens":null,"reasoning_tokens":null,"cost":{"amount":null,"source":"unknown"}}`
	if b, _ := json.Marshal(u); string(b) != wantUsage {
		t.Fatalf("usage JSON changed:\n%s", b)
	}
	r := runner.Result{TaskID: "t", AttemptID: "a", Fingerprint: "f", Status: runner.StatusOK, Payload: json.RawMessage(`{"ok":true}`), Usage: u,
		Backend: runner.Identity{Kind: "k", RequestedModel: "m", AdapterVersion: "v"}}
	wantResult := `{"task_id":"t","attempt_id":"a","fingerprint":"f","status":"ok","payload":{"ok":true},"diagnostics":{},"usage":` + wantUsage + `,"backend":{"kind":"k","requested_model":"m","actual_model":"","adapter_version":"v","server_version":""}}`
	if b, _ := json.Marshal(r); string(b) != wantResult {
		t.Fatalf("result JSON changed:\n%s", b)
	}
	var a runner.Aggregate
	if err := a.Add(u); err != nil {
		t.Fatal(err)
	}
	wantAgg := `{"attempts":1,"provider_requests":{"known":1,"unknown_attempts":0},"input_tokens":{"known":2,"unknown_attempts":0},"output_tokens":{"known":1,"unknown_attempts":0},"cache_read_tokens":{"known":0,"unknown_attempts":1},"cache_write_tokens":{"known":0,"unknown_attempts":1},"reasoning_tokens":{"known":0,"unknown_attempts":1},"unknown_cost_attempts":1}`
	if b, _ := json.Marshal(a); string(b) != wantAgg {
		t.Fatalf("aggregate JSON changed:\n%s", b)
	}
}

func TestLegacyProfileFingerprintGolden(t *testing.T) {
	p := runner.Profile{Kind: "openai-compatible", BaseURL: "http://127.0.0.1:1/v1", Model: "m", ModelRevision: "r", MaxOutputTokens: 100, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "openaicompat/1"}
	got, err := runner.Fingerprint(runner.Request{TaskID: "t", AttemptID: "a", Instructions: "i", Input: "in", Schema: []byte(`{"type":"object"}`)}, p)
	if err != nil || got != "ef926bbe7c1a4bcc7cafe13e7639852a4e87d1eac2cc26ab9d287654742ea7e5" {
		t.Fatalf("legacy fingerprint changed: %s %v", got, err)
	}
	// the new wire fields change the fingerprint only when set
	p.APIVersion = "2026-10-21"
	if got2, _ := runner.Fingerprint(runner.Request{TaskID: "t", AttemptID: "a", Instructions: "i", Input: "in", Schema: []byte(`{"type":"object"}`)}, p); got2 == got {
		t.Fatal("api_version does not enter the fingerprint")
	}
}

func TestBillingValidate(t *testing.T) {
	ok := []runner.BillingBasis{
		{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceStopOK},
		{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceStopOther},
		{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceRefusalEarlyBilled},
		{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceRefusalMidOutput},
		{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceNoRequest},
		{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceRefusalEarlyFree},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceRefusalUnknownCategory},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceCancelledAfterSend},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceHTTPErrorUnproven},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceModelMismatch},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceFallbackMarker},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceUsageIncomplete},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceInvalidBasis},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceNonstandardTier},
		{Certainty: runner.BillingUncertain, Policy: "anthropic-refusal-billing/2026-11-10", Evidence: runner.EvidenceHTTPErrorUnproven},
	}
	for _, b := range ok {
		if err := b.Validate(); err != nil {
			t.Errorf("%+v: %v", b, err)
		}
	}
	bad := []runner.BillingBasis{
		{}, // a present but empty basis is not legacy
		{Certainty: runner.BillingChargeable},
		{Certainty: "paid", Evidence: runner.EvidenceStopOK},
		{Certainty: runner.BillingChargeable, Evidence: "vibes"},
		{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceNoRequest},
		{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceModelMismatch},
		{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceStopOK},
		{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceHTTPErrorUnproven},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceNoRequest},
		{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceStopOK},
		{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceNonstandardTier},
		{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceNonstandardTier},
		{Certainty: runner.BillingUncertain, Policy: string(make([]byte, 300)), Evidence: runner.EvidenceHTTPErrorUnproven},
	}
	for _, b := range bad {
		if err := b.Validate(); !errors.Is(err, runner.ErrUsage) {
			t.Errorf("%+v accepted: %v", b, err)
		}
	}
	var nilBasis *runner.BillingBasis
	if err := nilBasis.Validate(); err != nil {
		t.Errorf("nil is legacy and valid: %v", err)
	}
}

func billedBackend(b *runner.BillingBasis, oneH *int64) *fakeBackend {
	return &fakeBackend{prof: prof(), fn: func(ctx context.Context, req runner.Request) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1}`), Usage: runner.Usage{
			ProviderRequests: p64(1), InputTokens: p64(10), OutputTokens: p64(2), CacheWriteTokens: p64(4), CacheWrite1hTokens: oneH, Billing: b}}
	}}
}

func TestBillingRoundTripAndAggregate(t *testing.T) {
	basis := &runner.BillingBasis{Certainty: runner.BillingChargeable, Policy: "p/1", Evidence: runner.EvidenceStopOK}
	res, err := runner.Run(context.Background(), billedBackend(basis, p64(1)), baseReq())
	if err != nil || res.Status != runner.StatusOK {
		t.Fatalf("%v %s", err, res.Status)
	}
	if res.Usage.Billing == nil || *res.Usage.Billing != *basis || res.Usage.Billing == basis {
		t.Fatalf("sanitized billing %+v must equal and not alias the backend's", res.Usage.Billing)
	}
	if res.Usage.CacheWrite1hTokens == nil || *res.Usage.CacheWrite1hTokens != 1 {
		t.Fatalf("1h tokens %v", res.Usage.CacheWrite1hTokens)
	}
	b, _ := json.Marshal(res)
	var back runner.Result
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back.Usage, res.Usage) {
		t.Fatalf("round trip: %v\n%+v\n%+v", err, back.Usage, res.Usage)
	}
	// an unset basis stays unset and stays out of the JSON
	res, _ = runner.Run(context.Background(), billedBackend(nil, nil), baseReq())
	b, _ = json.Marshal(res.Usage)
	if res.Usage.Billing != nil || res.Usage.CacheWrite1hTokens != nil || strings.Contains(string(b), "billing") || strings.Contains(string(b), "cache_write_1h") {
		t.Fatalf("legacy usage grew fields: %s", b)
	}
}

// R2: an invalid basis is never read as legacy; it degrades to uncertain.
func TestInvalidBillingSanitizedToUncertain(t *testing.T) {
	for _, b := range []*runner.BillingBasis{{}, {Certainty: runner.BillingFreeProven, Evidence: "bogus"}, {Certainty: "x", Evidence: runner.EvidenceStopOK}} {
		res, _ := runner.Run(context.Background(), billedBackend(b, nil), baseReq())
		if res.Usage.Billing == nil || res.Usage.Billing.Certainty != runner.BillingUncertain || res.Usage.Billing.Evidence != runner.EvidenceInvalidBasis {
			t.Errorf("%+v became %+v", b, res.Usage.Billing)
		}
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 10 {
			t.Errorf("known counters were lost: %+v", res.Usage)
		}
	}
}

func TestCacheWrite1hSanitized(t *testing.T) {
	for name, oneH := range map[string]*int64{"negative": p64(-1), "above total": p64(5)} {
		res, _ := runner.Run(context.Background(), billedBackend(nil, oneH), baseReq())
		if res.Usage.CacheWrite1hTokens != nil {
			t.Errorf("%s: kept %d", name, *res.Usage.CacheWrite1hTokens)
		}
		if res.Usage.CacheWriteTokens == nil || *res.Usage.CacheWriteTokens != 4 || res.Usage.InputTokens == nil {
			t.Errorf("%s: neighbours must stay known: %+v", name, res.Usage)
		}
	}
}

func TestAggregateBillingByCertainty(t *testing.T) {
	mk := func(c runner.BillingCertainty, ev string) runner.Usage {
		return runner.Usage{AdapterAttempts: 1, ProviderRequests: p64(1), InputTokens: p64(1), OutputTokens: p64(1), Cost: runner.Cost{Source: runner.CostUnknown},
			Billing: &runner.BillingBasis{Certainty: c, Evidence: ev}}
	}
	var a runner.Aggregate
	for _, u := range []runner.Usage{
		mk(runner.BillingChargeable, runner.EvidenceStopOK), mk(runner.BillingChargeable, runner.EvidenceStopOK),
		mk(runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree), mk(runner.BillingUncertain, runner.EvidenceHTTPErrorUnproven),
		mk(runner.BillingChargeable, runner.EvidenceStopOK), // the last attempt must not stand for the rest
	} {
		if err := a.Add(u); err != nil {
			t.Fatal(err)
		}
	}
	want := map[runner.BillingCertainty]int64{runner.BillingChargeable: 3, runner.BillingFreeProven: 1, runner.BillingUncertain: 1}
	if !reflect.DeepEqual(a.BillingByCertainty, want) {
		t.Fatalf("%v", a.BillingByCertainty)
	}
	b, _ := json.Marshal(a)
	if !strings.Contains(string(b), `"billing_by_certainty":{"chargeable":3,"free_proven":1,"uncertain":1}`) {
		t.Fatalf("%s", b)
	}
	// legacy usage adds no entries
	var legacy runner.Aggregate
	legacy.Add(runner.Usage{AdapterAttempts: 1, Cost: runner.Cost{Source: runner.CostUnknown}})
	if legacy.BillingByCertainty != nil {
		t.Fatalf("%v", legacy.BillingByCertainty)
	}
}

// R2: Add is atomic, including on the map and on the 1h check.
func TestAggregateAddAtomicOnBillingErrors(t *testing.T) {
	var a runner.Aggregate
	good := runner.Usage{AdapterAttempts: 1, InputTokens: p64(1), Cost: runner.Cost{Source: runner.CostUnknown}, Billing: &runner.BillingBasis{Certainty: runner.BillingUncertain, Evidence: runner.EvidenceHTTPErrorUnproven}}
	if err := a.Add(good); err != nil {
		t.Fatal(err)
	}
	snap, _ := json.Marshal(a)
	bad := []runner.Usage{
		{AdapterAttempts: 1, InputTokens: p64(9), Cost: runner.Cost{Source: runner.CostUnknown}, Billing: &runner.BillingBasis{Certainty: runner.BillingChargeable}},
		{AdapterAttempts: 1, InputTokens: p64(9), CacheWriteTokens: p64(3), CacheWrite1hTokens: p64(4), Cost: runner.Cost{Source: runner.CostUnknown}, Billing: good.Billing},
		{AdapterAttempts: 1, InputTokens: p64(9), CacheWrite1hTokens: p64(1), Cost: runner.Cost{Source: runner.CostUnknown}, Billing: good.Billing},
		{AdapterAttempts: 1, InputTokens: p64(9), CacheWriteTokens: p64(3), CacheWrite1hTokens: p64(-1), Cost: runner.Cost{Source: runner.CostUnknown}, Billing: good.Billing},
	}
	for i, u := range bad {
		if err := a.Add(u); !errors.Is(err, runner.ErrUsage) {
			t.Errorf("case %d accepted: %v", i, err)
		}
		if now, _ := json.Marshal(a); string(now) != string(snap) {
			t.Fatalf("case %d changed the aggregate:\n%s\n%s", i, snap, now)
		}
	}
	// the map is copied, not shared with a prior value of the aggregate
	copyA := a
	if err := a.Add(good); err != nil {
		t.Fatal(err)
	}
	if copyA.BillingByCertainty[runner.BillingUncertain] != 1 || a.BillingByCertainty[runner.BillingUncertain] != 2 {
		t.Fatalf("map aliased: %v %v", copyA.BillingByCertainty, a.BillingByCertainty)
	}
}

func TestAggregateZeroAttemptWithBillingIsIdentity(t *testing.T) {
	var a runner.Aggregate
	u := runner.Usage{AdapterAttempts: 0, ProviderRequests: p64(0), Cost: runner.Cost{Source: runner.CostUnknown}}
	u.Billing = &runner.BillingBasis{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceNoRequest}
	if err := a.Add(u); err != nil || a.BillingByCertainty != nil || a.Attempts != 0 {
		t.Fatalf("%v %+v", err, a)
	}
}
