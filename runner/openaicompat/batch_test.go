package openaicompat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/openaicompat"
)

func batchClient(t *testing.T, base string) *openaicompat.BatchClient {
	t.Helper()
	b, err := openaicompat.NewBatch(openaicompat.Config{BaseURL: base + "/v1", Model: "m", ModelRevision: "r", MaxOutputTokens: 77, SchemaMode: runner.SchemaModeNative})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBatchCodecAndBilling(t *testing.T) {
	var hits atomic.Int64
	s := serve(t, "{}", &hits)
	b := batchClient(t, s.URL)
	line, fp, err := b.Encode(req())
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		ID, Method, URL string
		Body            map[string]any
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(line, &envelope) != nil {
		t.Fatal("JSONL")
	}
	json.Unmarshal(envelope["custom_id"], &row.ID)
	json.Unmarshal(envelope["method"], &row.Method)
	json.Unmarshal(envelope["url"], &row.URL)
	json.Unmarshal(envelope["body"], &row.Body)
	syncBackend := newBackend(t, s.URL, func(c *openaicompat.Config) { c.SchemaMode = runner.SchemaModeNative })
	syncFP, _ := runner.Fingerprint(req(), syncBackend.Profile())
	if row.ID != "a" || row.Method != "POST" || row.URL != openaicompat.BatchEndpoint || row.Body["model"] != "m" || row.Body["response_format"] == nil || fp == syncFP || !bytes.HasSuffix(line, []byte("\n")) {
		t.Fatalf("bad envelope or shared tariff identity: %s", line)
	}
	if got := run(t, b, req()); got.ErrorCode != runner.CodeUnsupported || hits.Load() != 0 {
		t.Fatal("inline batch dispatch")
	}
	for _, tc := range []struct {
		name, body string
		status     runner.Status
		billing    runner.BillingCertainty
	}{
		{"ok", `{"custom_id":"a","response":{"status_code":200,"body":` + chat(`{"n":4}`, "stop", "", `{"prompt_tokens":11,"completion_tokens":3}`) + `}}`, runner.StatusOK, runner.BillingChargeable},
		{"paid invalid schema", `{"custom_id":"a","response":{"status_code":200,"body":` + chat(`{"n":"x"}`, "stop", "", `{"prompt_tokens":11,"completion_tokens":3}`) + `}}`, runner.StatusFailed, runner.BillingChargeable},
		{"unexecuted", `{"custom_id":"a","error":{"code":"batch_expired"}}`, runner.StatusFailed, runner.BillingFreeProven},
		{"unknown error", `{"custom_id":"a","error":{"code":"server_error"}}`, runner.StatusUnknown, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item, err := openaicompat.ParseBatchItem([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			res, err := b.Decode(ctx, req(), item)
			if err != nil || res.Status != tc.status || res.Fingerprint != fp {
				t.Fatalf("%+v %v", res, err)
			}
			if tc.billing != "" && (res.Usage.Billing == nil || res.Usage.Billing.Certainty != tc.billing) {
				t.Fatalf("billing %+v", res.Usage)
			}
			item.ID = "wrong"
			if _, err = b.Decode(ctx, req(), item); err == nil {
				t.Fatal("foreign result accepted")
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatal("codec made HTTP call")
	}
}

func TestBatchHTTPLifecycleNoRetries(t *testing.T) {
	var creates atomic.Int64
	metadata := `{"id":"batch_1","input_file_id":"file_in","endpoint":"/v1/chat/completions","status":"completed","output_file_id":"file_out","metadata":{"minerva_plan":"plan"},"request_counts":{"total":1,"completed":1,"failed":0}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("purpose") != "batch" {
				t.Error("multipart purpose")
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			raw, _ := io.ReadAll(f)
			if string(raw) != "{}\n" {
				t.Error("upload changed")
			}
			io.WriteString(w, `{"id":"file_in"}`)
		case "POST /v1/batches":
			creates.Add(1)
			var v map[string]any
			json.NewDecoder(r.Body).Decode(&v)
			if v["completion_window"] != "24h" || v["input_file_id"] != "file_in" {
				t.Error("create binding")
			}
			// The server has created the batch but its reply is lost.
			h, _, _ := w.(http.Hijacker).Hijack()
			h.Close()
		case "GET /v1/batches":
			if r.URL.Query().Get("after") == "" {
				io.WriteString(w, `{"data":[],"has_more":true,"last_id":"batch_old"}`)
			} else {
				io.WriteString(w, `{"data":[`+metadata+`],"has_more":false}`)
			}
		case "GET /v1/batches/batch_1":
			io.WriteString(w, metadata)
		case "GET /v1/files/file_out/content":
			io.WriteString(w, "opaque result\n")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer s.Close()
	b := batchClient(t, s.URL)
	ctx := context.Background()
	id, err := b.Upload(ctx, "input.jsonl", []byte("{}\n"))
	if err != nil || id != "file_in" {
		t.Fatalf("%s %v", id, err)
	}
	_, err = b.Create(ctx, id, "plan")
	var be *openaicompat.BatchError
	if !errors.As(err, &be) || !be.Dispatched || creates.Load() != 1 || strings.Contains(err.Error(), s.URL) {
		t.Fatalf("ambiguous create %v calls=%d", err, creates.Load())
	}
	found, err := b.Find(ctx, id, "plan")
	if err != nil || len(found) != 1 {
		t.Fatalf("find %+v %v", found, err)
	}
	v, err := b.Poll(ctx, found[0].ID)
	if err != nil || !v.Terminal() {
		t.Fatalf("poll %+v %v", v, err)
	}
	var out bytes.Buffer
	if err = b.Download(ctx, v.OutputFileID, &out); err != nil || out.String() != "opaque result\n" || creates.Load() != 1 {
		t.Fatalf("download %v", err)
	}
}
