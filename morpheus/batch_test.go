package morpheus

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/openaicompat"
	"github.com/YegorMy/minerva/storage"
)

type batchTestPrice struct{}

type batchLostAccept struct {
	DriverStore
	once bool
}

func (s *batchLostAccept) AcceptAttemptResult(ctx context.Context, a model.Auth, r model.AttemptResult, p []byte, c model.ClaimToken) (storage.AcceptOutcome, error) {
	o, err := s.DriverStore.AcceptAttemptResult(ctx, a, r, p, c)
	if err == nil && s.once {
		s.once = false
		return o, errors.New("synthetic lost accounting reply")
	}
	return o, err
}

func (batchTestPrice) PriceTableID() string                                  { return "pt-1" }
func (batchTestPrice) Reserve(runner.Profile, runner.Request) (int64, error) { return 1000, nil }
func (batchTestPrice) Cost(_ runner.Profile, u runner.Usage) (int64, bool) {
	return 777, u.Billing != nil && u.Billing.Certainty == runner.BillingChargeable && u.InputTokens != nil && u.OutputTokens != nil
}

func TestBatchDurableLifecycleLostSubmitPartialAndReplay(t *testing.T) {
	e := newEnv(t, true, time.Now().UTC())
	var plan batchPlan
	var creates, downloads atomic.Int64
	remote := func() map[string]any {
		return map[string]any{"id": "batch_1", "input_file_id": "file_in", "endpoint": openaicompat.BatchEndpoint, "status": "completed", "output_file_id": "file_out", "error_file_id": "file_err", "metadata": map[string]string{"minerva_plan": plan.ID}, "request_counts": map[string]int{"total": 3, "completed": 1, "failed": 2}}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			io.Copy(io.Discard, r.Body)
			io.WriteString(w, `{"id":"file_in"}`)
		case "POST /v1/batches":
			creates.Add(1)
			totals, err := e.st.LedgerTotals(e.ctx, pa, e.job.LedgerID)
			if err != nil || totals.OpenReservedPico != 3000 {
				t.Error("remote submit before whole shard funded", totals, err)
			}
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case "GET /v1/batches":
			json.NewEncoder(w).Encode(map[string]any{"data": []any{remote()}, "has_more": false})
		case "GET /v1/batches/batch_1":
			json.NewEncoder(w).Encode(remote())
		case "GET /v1/files/file_out/content":
			n := downloads.Add(1)
			body := map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(outputFor(plan.Entries[0].Request, "good"))}}}, "usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 10}}
			row := map[string]any{"custom_id": plan.Entries[0].Request.AttemptID, "response": map[string]any{"status_code": 200, "body": body}}
			raw, _ := json.Marshal(row)
			raw = append(raw, '\n')
			raw = append(raw, raw...) // identical duplicate is replay, not double spend
			if n == 1 {
				// A valid first row followed by a dropped connection must not be
				// published as a complete file or applied before a successful retry.
				w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
				w.Write(raw[:len(raw)/2])
				w.(http.Flusher).Flush()
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
				return
			}
			w.Write(raw)
		case "GET /v1/files/file_err/content":
			downloads.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"custom_id": plan.Entries[1].Request.AttemptID, "error": map[string]string{"code": "batch_expired"}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer s.Close()
	client, err := openaicompat.NewBatch(openaicompat.Config{BaseURL: s.URL + "/v1", Model: "m", ModelRevision: "r", SchemaMode: runner.SchemaModeNative, MaxOutputTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.RunnerProfile, e.cfg.RunnerProfileID = client.Profile(), model.RunnerProfileDigest(client.Profile())
	e.job = e.newJob("batch-ledger", model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(3000), MaxCallsPerWork: 1})
	makeRun := func() *BatchRun {
		x, err := New(pa, e.st, BackendGenerator(client), batchTestPrice{}, nil, Config{Owner: "batch-test", Template: &e.tmpl, Apply: e.st})
		if err != nil {
			t.Fatal(err)
		}
		b, err := NewBatchRun(x, e.st, client, filepath.Join(e.root, "batch"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	b := makeRun()
	d, err := NewDriver(b.ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Plan(e.ctx); err != nil {
		t.Fatal(err)
	}
	sum, err := b.Prepare(e.ctx, e.job.ID, BatchLimits{Requests: 4, FileBytes: 1 << 20, InputTokens: 1 << 20})
	if err != nil || sum.Requests != 3 || sum.ReservePico != 3000 {
		t.Fatalf("prepare %+v %v", sum, err)
	}
	plan, _, err = b.load(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e.count("SELECT count(*) FROM extraction_attempts") != 0 {
		t.Fatal("prepare reserved money")
	}
	overlap, err := NewBatchRun(b.ex, e.st, client, filepath.Join(e.root, "overlap"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = overlap.Prepare(e.ctx, e.job.ID, BatchLimits{Requests: 1, FileBytes: 1 << 20, InputTokens: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err = b.ex.RunWindow(e.ctx, e.job.ID, plan.Entries[0].Work); model.ReasonOf(err) != model.ReasonUnsupportedMode {
		t.Fatal("inline run accepted batch profile", err)
	}
	if _, err = b.Submit(e.ctx); err == nil {
		t.Fatal("lost Create reply accepted")
	}
	sum, err = b.Submit(e.ctx)
	if err != nil || sum.BatchID != "batch_1" || creates.Load() != 1 {
		t.Fatalf("reconcile %+v %v creates=%d", sum, err, creates.Load())
	}
	if _, err = overlap.Submit(e.ctx); model.ReasonOf(err) != model.ReasonClaimHeld || creates.Load() != 1 {
		t.Fatal("overlapping prepared shard reused a queued claim", err)
	}
	// A new store handle and Executor collect the queued claims after lease expiry.
	if err = e.st.Close(); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(e.root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	e.st, err = sqlite.Open(e.ctx, e.root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer e.st.Close()
	b = makeRun()
	if _, err = b.Poll(e.ctx); err != nil {
		t.Fatal(err)
	}
	lost := &batchLostAccept{DriverStore: e.st, once: true}
	b.st, b.ex.st = lost, lost
	if _, err = b.Collect(e.ctx); err == nil {
		t.Fatal("dropped download did not interrupt collect")
	}
	if _, err = os.Stat(filepath.Join(b.dir, "output.jsonl")); !os.IsNotExist(err) {
		t.Fatal("partial download was published")
	}
	held, err := e.st.LedgerTotals(e.ctx, pa, e.job.LedgerID)
	if err != nil || held.OpenReservedPico != 3000 || held.MeteredPicoUSD != 0 || held.UnknownAttempts != 0 {
		t.Fatal("failed fetch altered accounting", held, err)
	}
	if _, err = b.Collect(e.ctx); err == nil {
		t.Fatal("injected lost accounting reply did not interrupt collect")
	}
	sum, err = b.Collect(e.ctx)
	if err != nil || sum.Accounted != 3 || sum.Missing != 1 || sum.Applied != 1 {
		t.Fatalf("collect %+v %v", sum, err)
	}
	totals, err := e.st.LedgerTotals(e.ctx, pa, e.job.LedgerID)
	if err != nil || totals.MeteredPicoUSD != 777 || totals.UnknownReservedPico != 1000 || totals.OpenReservedPico != 0 || totals.UnknownAttempts != 1 {
		t.Fatalf("money %+v %v", totals, err)
	}
	if _, err = b.Collect(e.ctx); err != nil {
		t.Fatal(err)
	}
	again, _ := e.st.LedgerTotals(e.ctx, pa, e.job.LedgerID)
	if again != totals || creates.Load() != 1 || downloads.Load() != 3 {
		t.Fatal("replay changed money or resent/downloaded", again)
	}
	for _, name := range []string{"PLAN.json", "STATE.json", "input.jsonl", "output.jsonl", "errors.jsonl"} {
		info, err := os.Stat(filepath.Join(b.dir, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("private file", name, err)
		}
	}
}

func TestBatchValidationFailureSettlesUnexecutedAtZero(t *testing.T) {
	e := newEnv(t, true, time.Now().UTC())
	client, err := openaicompat.NewBatch(openaicompat.Config{BaseURL: "http://127.0.0.1:1/v1", Model: "m", ModelRevision: "r", SchemaMode: runner.SchemaModeNative, MaxOutputTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.RunnerProfile, e.cfg.RunnerProfileID = client.Profile(), model.RunnerProfileDigest(client.Profile())
	e.job = e.newJob("validation-ledger", model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(4000), MaxCallsPerWork: 2})
	ex, err := New(pa, e.st, BackendGenerator(client), batchTestPrice{}, nil, Config{Owner: "validation-test", Template: &e.tmpl, Apply: e.st})
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Plan(e.ctx); err != nil {
		t.Fatal(err)
	}
	b, err := NewBatchRun(ex, e.st, client, filepath.Join(e.root, "validation"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Prepare(e.ctx, e.job.ID, BatchLimits{Requests: 4, FileBytes: 1 << 20, InputTokens: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	p, state, err := b.load(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	js, err := ex.StartJob(e.ctx, p.JobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range p.Entries {
		cp, err := e.st.LoadCapture(e.ctx, pa, v.Work)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := e.st.AdmitAndClaimFenced(e.ctx, pa, js.s.fence, model.AdmitRequest{WorkEpoch: v.Work, AttemptID: v.Request.AttemptID, Fingerprint: v.Fingerprint, ReservePicoUSD: v.ReservePico, Guard: cp.Guard})
		if err != nil {
			t.Fatal(err)
		}
		if err = e.st.QueueAttempt(e.ctx, pa, js.s.fence, claim.Attempt.ID, claim.Token); err != nil {
			t.Fatal(err)
		}
	}
	js.Close()
	// Synthetic terminal metadata from the provider: validation failed, no outputs.
	state.Admitted, state.SubmitIntent, state.InputFileID = true, true, "file_validation"
	state.Remote = &openaicompat.Batch{ID: "batch_validation", InputFileID: state.InputFileID, Endpoint: openaicompat.BatchEndpoint, Status: "failed", Metadata: map[string]string{"minerva_plan": p.ID}}
	// Validation may attach a diagnostic error file; it is not a result file.
	// No network is available here, so collection must rely on the failed status.
	state.Remote.ErrorFileID = "file_validation_diagnostics"
	if err = b.save(state); err != nil {
		t.Fatal(err)
	}
	sum, err := b.Collect(e.ctx)
	if err != nil || sum.Accounted != 4 || sum.Missing != 0 || sum.Applied != 0 {
		t.Fatalf("collect %+v %v", sum, err)
	}
	totals, err := e.st.LedgerTotals(e.ctx, pa, e.job.LedgerID)
	if err != nil || totals != (model.LedgerTotals{}) {
		t.Fatalf("unexecuted money %+v %v", totals, err)
	}
	if _, err = b.Collect(e.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBatchDecodeCancelledCollectorRetainsPaidUsage(t *testing.T) {
	client, err := openaicompat.NewBatch(openaicompat.Config{BaseURL: "http://127.0.0.1:1/v1", Model: "m", ModelRevision: "r", SchemaMode: runner.SchemaModeNative, MaxOutputTokens: 20})
	if err != nil {
		t.Fatal(err)
	}
	req := runner.Request{TaskID: "task", AttemptID: "attempt", Instructions: "test", Input: "synthetic", Schema: []byte(`{"type":"object","properties":{},"additionalProperties":false}`)}
	item, err := openaicompat.ParseBatchItem([]byte(`{"custom_id":"attempt","response":{"status_code":200,"body":{"choices":[{"finish_reason":"stop","message":{"content":"{}"}}],"usage":{"prompt_tokens":4,"completion_tokens":2}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := client.Decode(ctx, req, item)
	if err != nil || res.Status != runner.StatusOK || res.Usage.Billing.Certainty != runner.BillingChargeable {
		t.Fatalf("cancel lost paid response %+v %v", res, err)
	}
}
