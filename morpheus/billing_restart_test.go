package morpheus

// A10 (anthropic backend slice B): a restarted durable job keeps the unknown reserve and the
// typed billing statement of an attempt; equal counters settle differently by certainty.
//
//	TestRestartKeepsUnknownReserveAndBilling      uncertain keeps the reserve, free_proven settles 0,
//	                                              chargeable books the tariff; Billing round-trips a restart
//	TestUncertainBillingIsNeverAProvenNoCall      ProviderRequests=0 does not override an uncertain basis

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// billingPrice prices like the real table: uncertain/invalid is unknown, free_proven is zero,
// chargeable and legacy are the fixed fake cost.
type billingPrice struct{ fakePrice }

func (p *billingPrice) Cost(_ runner.Profile, u runner.Usage) (int64, bool) {
	if b := u.Billing; b != nil {
		if b.Validate() != nil {
			return 0, false
		}
		switch b.Certainty {
		case runner.BillingUncertain:
			return 0, false
		case runner.BillingFreeProven:
			return 0, true
		}
	}
	return p.cost, p.costOK
}

// billingExec is a live executor over e.st that prices through ps.
func (e *env) billingExec(ps PriceSeam) *Executor {
	e.t.Helper()
	tm := e.tmpl
	x, err := New(pa, e.st, e.gen, ps, nil, Config{Owner: "w1", LeaseTTL: 60 * time.Second, Template: &tm})
	if err != nil {
		e.t.Fatal(err)
	}
	return x
}

func refusalResult(req runner.Request, b *runner.BillingBasis, requests int64) runner.Result {
	r := resultOf(req, runner.StatusFailed, nil)
	r.ErrorCode = runner.CodeRefusal
	r.Usage.ProviderRequests = &requests
	r.Usage.Billing = b
	return r
}

func TestRestartKeepsUnknownReserveAndBilling(t *testing.T) {
	e := newEnv(t, true)
	bp := &billingPrice{fakePrice: *e.ps}
	const policy = "anthropic-refusal-billing/2026-11-10"
	cases := []struct {
		name         string
		basis        runner.BillingBasis
		wantMetered  int64
		wantUnknown  int64
		wantUnkAtt   int64
		wantOpenZero bool
	}{
		{"uncertain", runner.BillingBasis{Certainty: runner.BillingUncertain, Policy: policy, Evidence: runner.EvidenceRefusalUnknownCategory}, 0, 1000, 1, true},
		{"free_proven", runner.BillingBasis{Certainty: runner.BillingFreeProven, Policy: policy, Evidence: runner.EvidenceRefusalEarlyFree}, 0, 0, 0, true},
		{"chargeable", runner.BillingBasis{Certainty: runner.BillingChargeable, Policy: policy, Evidence: runner.EvidenceRefusalEarlyBilled}, 777, 0, 0, true},
	}
	type seen struct {
		job model.JobRecord
		we  model.WorkEpoch
	}
	var jobs []seen
	for i, c := range cases {
		b := c.basis
		e.gen.build = func(req runner.Request) runner.Result { return refusalResult(req, &b, 1) }
		job := e.newJob("ledger-billing-"+c.name, e.job.Budget)
		we := e.work(i, job)
		if _, err := e.billingExec(bp).RunWindow(e.ctx, job.ID, we); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if n := e.gen.count(); n != i+1 {
			t.Fatalf("%s: %d provider calls in total: a refusal is never retried or fallen back", c.name, n)
		}
		jobs = append(jobs, seen{job, we})
	}

	// restart: close the store and open the same data directory again
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	bl, err := blobfs.New(filepath.Join(e.root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	st2, err := sqlite.Open(e.ctx, e.root, bl, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	for i, c := range cases {
		tot, err := st2.LedgerTotals(e.ctx, pa, jobs[i].job.LedgerID)
		if err != nil {
			t.Fatal(err)
		}
		if tot.MeteredPicoUSD != c.wantMetered || tot.UnknownReservedPico != c.wantUnknown || tot.UnknownAttempts != c.wantUnkAtt || tot.OpenReservedPico != 0 {
			t.Errorf("%s after restart: %+v want metered %d unknown %d (attempts %d), nothing open", c.name, tot, c.wantMetered, c.wantUnknown, c.wantUnkAtt)
		}
		d, err := st2.LoadWork(e.ctx, pa, jobs[i].we.WorkKey)
		if err != nil {
			t.Fatal(err)
		}
		var atts []model.AttemptRecord
		for _, ep := range d.Epochs {
			atts = append(atts, ep.Attempts...)
		}
		if len(atts) != 1 {
			t.Fatalf("%s: %d attempts", c.name, len(atts))
		}
		got := atts[0].Usage
		if !reflect.DeepEqual(got.Billing, &cases[i].basis) {
			t.Errorf("%s: billing after restart %+v want %+v", c.name, got.Billing, cases[i].basis)
		}
		// equal honest counters in every case
		if got.InputTokens == nil || *got.InputTokens != 100 || got.OutputTokens == nil || *got.OutputTokens != 20 || got.ProviderRequests == nil || *got.ProviderRequests != 1 {
			t.Errorf("%s: counters lost: %+v", c.name, got)
		}
	}
}

// A zero provider-request counter is evidence of a no-call only when the basis does not say
// otherwise: an uncertain or invalid statement keeps the reserve held.
func TestUncertainBillingIsNeverAProvenNoCall(t *testing.T) {
	e := newEnv(t, true)
	bp := &billingPrice{fakePrice: *e.ps}
	bad := &runner.BillingBasis{Certainty: runner.BillingUncertain, Policy: "p", Evidence: runner.EvidenceCancelledAfterSend}
	invalid := &runner.BillingBasis{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceHTTPErrorUnproven}
	for i, b := range []*runner.BillingBasis{bad, invalid} {
		b := b
		e.gen.build = func(req runner.Request) runner.Result { return refusalResult(req, b, 0) }
		job := e.newJob("ledger-nocall-"+string(rune('a'+i)), e.job.Budget)
		we := e.work(i, job)
		if _, err := e.billingExec(bp).RunWindow(e.ctx, job.ID, we); err != nil {
			t.Fatal(err)
		}
		tot := e.totals(job)
		if tot.UnknownReservedPico != 1000 || tot.MeteredPicoUSD != 0 {
			t.Errorf("case %d: %+v: the reserve must stay held", i, tot)
		}
	}
	// control: a proven no-call with no basis (legacy) or a no_request basis settles zero
	nb := &runner.BillingBasis{Certainty: runner.BillingFreeProven, Policy: "p", Evidence: runner.EvidenceNoRequest}
	for i, b := range []*runner.BillingBasis{nil, nb} {
		b := b
		e.gen.build = func(req runner.Request) runner.Result { return refusalResult(req, b, 0) }
		job := e.newJob("ledger-ctrl-"+string(rune('a'+i)), e.job.Budget)
		we := e.work(2+i, job)
		if _, err := e.billingExec(bp).RunWindow(e.ctx, job.ID, we); err != nil {
			t.Fatal(err)
		}
		if tot := e.totals(job); tot.UnknownReservedPico != 0 || tot.MeteredPicoUSD != 0 {
			t.Errorf("control %d: %+v", i, tot)
		}
	}
}
