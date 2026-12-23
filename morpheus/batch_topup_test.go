package morpheus

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/openaicompat"
)

// A new ledger shares work identities, not reservations. It skips queued, completed and
// unknown attempts from A, and can reuse an orphaned capture which never had an attempt.
func TestBatchTopupLedgerSkipsStartedWorkAndNeverChargesTwice(t *testing.T) {
	e := newEnvSized(t, true, 8, segBytes, time.Now().UTC())
	var creates atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			io.Copy(io.Discard, r.Body)
			io.WriteString(w, `{"id":"file_in"}`)
		case "POST /v1/batches":
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": fmt.Sprintf("batch_%d", creates.Add(1)), "input_file_id": req["input_file_id"], "endpoint": openaicompat.BatchEndpoint, "status": "in_progress", "metadata": req["metadata"]})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	client, err := openaicompat.NewBatch(openaicompat.Config{BaseURL: srv.URL + "/v1", Model: "m", ModelRevision: "r", SchemaMode: runner.SchemaModeNative, MaxOutputTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.RunnerProfile, e.cfg.RunnerProfileID = client.Profile(), model.RunnerProfileDigest(client.Profile())
	budget := model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(10_000), MaxCallsPerWork: 1}
	a := e.newJob("A", budget)
	x, err := New(pa, e.st, BackendGenerator(client), batchTestPrice{}, nil, Config{Owner: "topup-test", Template: &e.tmpl, Apply: e.st})
	if err != nil {
		t.Fatal(err)
	}
	planJob := func(id string) {
		t.Helper()
		d, err := NewDriver(x, e.st, DriverConfig{Auth: pa, Space: "a", JobID: id})
		if err != nil {
			t.Fatal(err)
		}
		if s, err := d.Plan(e.ctx); err != nil || s.Stop() != nil {
			t.Fatalf("plan %v %v", s, err)
		}
	}
	makeBatch := func(name string) *BatchRun {
		t.Helper()
		b, err := NewBatchRun(x, e.st, client, filepath.Join(e.root, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	limits := BatchLimits{Requests: 3, FileBytes: 1 << 20, InputTokens: 1 << 20}
	planJob(a.ID)
	old := makeBatch("a-sent")
	if _, err = old.Prepare(e.ctx, a.ID, limits); err != nil {
		t.Fatal(err)
	}
	aPlan, _, err := old.load(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.Submit(e.ctx); err != nil {
		t.Fatal(err)
	}
	// Settle two of A's three dispatches by their real queued claims; leave one queued.
	js, err := x.StartJob(e.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, status := range []runner.Status{runner.StatusOK, runner.StatusUnknown} {
		v := aPlan.Entries[i]
		wd, err := e.st.LoadWork(e.ctx, pa, v.Work.WorkKey)
		if err != nil {
			t.Fatal(err)
		}
		token := model.ClaimToken(wd.Epochs[0].ClaimSeq)
		res := resultOf(v.Request, status, outputFor(v.Request, "good"))
		if status == runner.StatusOK {
			res.Usage.Billing = &runner.BillingBasis{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceStopOK}
		}
		ar, payload := x.attemptResult(client.Profile(), v.Request, res, nil)
		if status == runner.StatusOK {
			if _, err = e.st.AcceptAttemptResult(e.ctx, pa, ar, payload, token); err != nil {
				t.Fatal(err)
			}
			if _, err = x.Resume(e.ctx, a.ID, v.Work); err != nil {
				t.Fatal(err)
			}
		} else if err = e.st.FinishAttempt(e.ctx, pa, ar, token); err != nil {
			t.Fatal(err)
		}
	}
	js.Close()
	orphan := makeBatch("a-capture-only")
	limits.Requests = 1
	if _, err = orphan.Prepare(e.ctx, a.ID, limits); err != nil {
		t.Fatal(err)
	}
	cp, _, err := orphan.load(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	before, err := e.st.LedgerTotals(e.ctx, pa, "A")
	if err != nil {
		t.Fatal(err)
	}
	if before.OpenReservedPico != 1000 || before.UnknownReservedPico != 1000 || before.MeteredPicoUSD != 777 {
		t.Fatalf("A exposure %v", before)
	}
	bJob := e.newJob("B", budget)
	planJob(bJob.ID)
	b := makeBatch("b-sent")
	limits.Requests = 100
	if _, err = b.Prepare(e.ctx, bJob.ID, limits); err != nil {
		t.Fatal(err)
	}
	bPlan, _, err := b.load(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(bPlan.Entries) == 0 || bPlan.Entries[0].Work != cp.Entries[0].Work {
		t.Fatal("orphan capture was not reused")
	}
	for _, v := range bPlan.Entries {
		for _, old := range aPlan.Entries {
			if old.Work == v.Work {
				t.Fatal("started A work dispatched on B")
			}
		}
	}
	for i := 0; i < 2; i++ {
		if _, err = b.Submit(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if creates.Load() != 2 {
		t.Fatalf("duplicate create: %d", creates.Load())
	}
	after, err := e.st.LedgerTotals(e.ctx, pa, "A")
	if err != nil || after != before {
		t.Fatalf("A changed %v %v", after, err)
	}
	bt, err := e.st.LedgerTotals(e.ctx, pa, "B")
	if err != nil || bt.OpenReservedPico != int64(len(bPlan.Entries))*1000 {
		t.Fatalf("B exposure %v %v", bt, err)
	}
	loaded, err := e.st.LoadJob(e.ctx, pa, a.ID)
	if err != nil || !loaded.Budget.Equal(a.Budget) {
		t.Fatal("A budget rewritten")
	}
	if _, err = orphan.Submit(e.ctx); model.ReasonOf(err) != model.ReasonClaimHeld {
		t.Fatalf("old capture stole B's claim: %v", err)
	}
	if creates.Load() != 2 {
		t.Fatal("old capture resubmitted")
	}
}
