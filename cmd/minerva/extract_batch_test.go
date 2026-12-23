package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/runner"
)

func TestBatchCLIEndToEndAndOfflinePrepare(t *testing.T) {
	x := newE2E(t, time.Now().UTC())
	var hits atomic.Int64
	var failPoll atomic.Int64
	var planID, inputID string
	var requests []runner.Request
	remote := func() map[string]any {
		return map[string]any{"id": "batch_cli", "input_file_id": "file_cli", "endpoint": "/v1/chat/completions", "status": "completed", "output_file_id": "file_result", "metadata": map[string]string{"minerva_plan": planID}, "request_counts": map[string]int{"total": len(requests), "completed": len(requests), "failed": 0}}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			dec := json.NewDecoder(f)
			for {
				var line struct {
					ID   string `json:"custom_id"`
					Body struct {
						Messages []struct {
							Content string `json:"content"`
						} `json:"messages"`
					} `json:"body"`
				}
				err = dec.Decode(&line)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Error(err)
					break
				}
				requests = append(requests, runner.Request{AttemptID: line.ID, Input: line.Body.Messages[1].Content})
			}
			io.WriteString(w, `{"id":"file_cli"}`)
		case "POST /v1/batches":
			var v struct {
				Input    string            `json:"input_file_id"`
				Metadata map[string]string `json:"metadata"`
			}
			json.NewDecoder(r.Body).Decode(&v)
			planID, inputID = v.Metadata["minerva_plan"], v.Input
			json.NewEncoder(w).Encode(remote())
		case "GET /v1/batches/batch_cli":
			if code := failPoll.Swap(0); code != 0 {
				w.WriteHeader(int(code))
				return
			}
			json.NewEncoder(w).Encode(remote())
		case "GET /v1/files/file_result/content":
			for i := len(requests) - 1; i >= 0; i-- {
				content := e2eOK(requests[i], runner.Cost{}).Payload
				var body any
				json.Unmarshal([]byte(chatBody(string(content))), &body)
				body.(map[string]any)["usage"].(map[string]any)["prompt_tokens_details"] = map[string]int{"cached_tokens": 0, "cache_write_tokens": 0}
				json.NewEncoder(w).Encode(map[string]any{"custom_id": requests[i].AttemptID, "response": map[string]any{"status_code": 200, "body": body}})
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer s.Close()
	runnerJSON := fmt.Sprintf(`{"provider":"openai-batch","base_url":%q,"model":"m","model_revision":"r","max_output_tokens":1000,"schema_mode":"native","api_key_env":"TEST_BATCH_KEY"}`, s.URL+"/v1")
	writeFile(t, filepath.Join(x.dir, "runner.json"), runnerJSON)
	b, err := batchRunner(filepath.Join(x.dir, "runner.json"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	x.price = writeFile(t, filepath.Join(x.dir, "batch-price.json"), fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":1000000,"output":2000000,"cache_read":100000,"cache_write":1250000},"reserve":{"pico_per_call":12000,"applies_when":{"max_input_bytes":8000,"max_output_tokens":1000}}}]}`, model.RunnerProfileDigest(b.Profile())))
	dir := filepath.Join(x.dir, "batch")
	do := func(args ...string) morpheus.BatchSummary {
		t.Helper()
		var out, stderr bytes.Buffer
		if err := execute(append([]string{"--data", x.data, "extract", "batch"}, args...), &out, &stderr); err != nil {
			t.Fatalf("CLI %v: %v %s", args, err, out.String())
		}
		var sum morpheus.BatchSummary
		if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
			t.Fatal(err, out.String())
		}
		return sum
	}
	runnerEnv.LookupEnv = func(string) (string, bool) { t.Fatal("offline prepare looked up a key"); return "", false }
	defer func() { runnerEnv.LookupEnv = nil }()
	prepared := do("prepare", "--space", "a", "--scope-file", x.scp, "--config", x.metCfg, "--ledger", "batch-cli-ledger", "--max-usd", "0.01", "--price-table", x.price, "--batch-dir", dir, "--queued-input-tokens", "1000000")
	if prepared.Requests != 4 || hits.Load() != 0 || prepared.ReservePico != 48000 {
		t.Fatalf("offline %+v hits=%d", prepared, hits.Load())
	}
	runnerEnv.LookupEnv = func(string) (string, bool) { return "synthetic-key", true }
	common := []string{"--batch-dir", dir, "--config", x.metCfg, "--price-table", x.price}
	do(append([]string{"submit"}, common...)...)
	if inputID != "file_cli" || planID != prepared.PlanID {
		t.Fatal("submit binding")
	}
	failPoll.Store(http.StatusServiceUnavailable)
	var transient, transientErr bytes.Buffer
	err = execute(append([]string{"--data", x.data, "extract", "batch", "poll"}, common...), &transient, &transientErr)
	if err == nil || !bytes.Contains(transient.Bytes(), []byte(`"code":"batch_fetch_retryable"`)) {
		t.Fatalf("fetch retry classification %v %s", err, transient.String())
	}
	failPoll.Store(http.StatusUnauthorized)
	transient.Reset()
	err = execute(append([]string{"--data", x.data, "extract", "batch", "poll"}, common...), &transient, &transientErr)
	if err == nil || bytes.Contains(transient.Bytes(), []byte(`"code":"batch_fetch_retryable"`)) {
		t.Fatal("permanent fetch failure was marked retryable")
	}
	writer, err := openExtractStore(context.Background(), x.data)
	if err != nil {
		t.Fatal(err)
	}
	do(append([]string{"poll"}, common...)...)
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	collected := do(append([]string{"collect"}, common...)...)
	if collected.Applied != 4 || collected.Accounted != 4 {
		t.Fatalf("collect %+v", collected)
	}
	var out, stderr bytes.Buffer
	if err := execute([]string{"--data", x.data, "extract", "status", "--space", "a", "--job", prepared.JobID}, &out, &stderr); err != nil {
		t.Fatal(err, out.String())
	}
	var rep report.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Status != "ok" || len(rep.Holes) != 0 || rep.Ledger.MeteredPico != 36 || rep.Ledger.UnknownAttempts != 0 || rep.Ledger.OpenReservePico != 0 {
		t.Fatalf("final report %s", out.String())
	}
	if _, err = os.Stat(filepath.Join(dir, "output.jsonl")); err != nil {
		t.Fatal(err)
	}
}
