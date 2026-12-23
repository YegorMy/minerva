package pricetable

import (
	"testing"

	"github.com/YegorMy/minerva/runner"
)

func withBilling(u runner.Usage, c runner.BillingCertainty, ev string) runner.Usage {
	u.Billing = &runner.BillingBasis{Certainty: c, Evidence: ev}
	return u
}

// A07: identical counters, different settlement.
func TestRefusalChargeableFreeProvenUncertain(t *testing.T) {
	tb := sonnetTable(t)
	u := usageOf(1200, 0, 900, 200, ptr(0))
	if got, ok := tb.Cost(prof, withBilling(u, runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled)); !ok || got != (100*2e12+900*1e11+200*2.5e12)/1e6 {
		t.Fatalf("chargeable: %d %v", got, ok)
	}
	if got, ok := tb.Cost(prof, withBilling(u, runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree)); !ok || got != 0 {
		t.Fatalf("free_proven: %d %v", got, ok)
	}
	if got, ok := tb.Cost(prof, withBilling(u, runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory)); ok || got != 0 {
		t.Fatalf("uncertain must stay unknown, not zero: %d %v", got, ok)
	}
	// legacy nil basis prices as before
	if got, ok := tb.Cost(prof, u); !ok || got == 0 {
		t.Fatalf("legacy: %d %v", got, ok)
	}
}

// R4: TestNoRequestNilUsageSettlesZero - a proven non-send needs no counters.
func TestNoRequestNilUsageSettlesZero(t *testing.T) {
	u := withBilling(runner.Usage{}, runner.BillingFreeProven, runner.EvidenceNoRequest)
	if got, ok := sonnetTable(t).Cost(prof, u); !ok || got != 0 {
		t.Fatalf("%d %v", got, ok)
	}
	// an independently proven free refusal does need valid counters
	u = withBilling(runner.Usage{}, runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree)
	if _, ok := sonnetTable(t).Cost(prof, u); ok {
		t.Fatal("early-free refusal without counters was settled as zero")
	}
	u = withBilling(runner.Usage{InputTokens: ptr(5), OutputTokens: ptr(0), CacheReadTokens: ptr(9)}, runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree)
	if _, ok := sonnetTable(t).Cost(prof, u); ok {
		t.Fatal("inconsistent counters")
	}
}

func TestInvalidBillingIsNeverLegacy(t *testing.T) {
	u := usageOf(1200, 50, 900, 200, ptr(0))
	for _, b := range []*runner.BillingBasis{{}, {Certainty: runner.BillingChargeable}, {Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceStopOK}, {Certainty: "free", Evidence: runner.EvidenceNoRequest}} {
		u.Billing = b
		if got, ok := sonnetTable(t).Cost(prof, u); ok || got != 0 {
			t.Errorf("%+v priced: %d %v", b, got, ok)
		}
	}
}

// The new claims exist only for metered (tiered) entries; older entries get no new assertions.
func TestFreeProvenOnlyOnMeteredEntries(t *testing.T) {
	u := withBilling(runner.Usage{}, runner.BillingFreeProven, runner.EvidenceNoRequest)
	for name, tb := range map[string]*Table{"rates /1": ratesTable(t), "reported /1": mustParse(t, reportedDoc())} {
		if got, ok := tb.Cost(prof, u); ok || got != 0 {
			t.Errorf("%s: free_proven accepted: %d %v", name, got, ok)
		}
	}
	// uncertain is unknown in every mode
	full := withBilling(runner.Usage{InputTokens: ptr(10), OutputTokens: ptr(10), CacheReadTokens: ptr(0), CacheWriteTokens: ptr(0)}, runner.BillingUncertain, runner.EvidenceHTTPErrorUnproven)
	if _, ok := ratesTable(t).Cost(prof, full); ok {
		t.Error("rates: uncertain priced")
	}
	rep := full
	amt := "0.001"
	rep.Cost = runner.Cost{Amount: &amt, Currency: "USD", Source: runner.CostReported}
	if _, ok := mustParse(t, reportedDoc()).Cost(prof, rep); ok {
		t.Error("reported_usd: uncertain priced")
	}
	// chargeable on a legacy entry is the plain tariff
	full.Billing = &runner.BillingBasis{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceStopOK}
	if got, ok := ratesTable(t).Cost(prof, full); !ok || got != 30 {
		t.Errorf("chargeable on rates: %d %v", got, ok)
	}
}
