package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func TestServeMatchesReadTools(t *testing.T) {
	e := newEvEnv(t)
	ctx := context.Background()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	var calls atomic.Int64
	server := embedServer(t, &calls)
	cfg := e.config(localCfg(server.URL))
	rr, _ := localReranker(t, e)
	emb, err := loadEmbedder(cfg, false, "build")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.Open(ctx, e.data, minerva.WithEmbedder(emb))
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.SearchSources(ctx, auth, model.SearchQuery{SpaceID: "personal", Text: "зимородок", Limit: 1})
	if err != nil || len(page.Results) != 1 {
		t.Fatalf("source %v %+v", err, page)
	}
	event, err := svc.OpenSource(ctx, auth, page.Results[0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	span := model.SpanRef{EventID: event.ID, Revision: event.Revision, PartIndex: 0, End: len(event.Parts[0].Text)}
	receipt, err := svc.Remember(ctx, auth, model.BeliefWrite{SpaceID: "personal", RequestID: "stdio", Statement: "kingfisher river preference", RecordKind: model.RecordFact, Attribution: model.AttributionUser, Basis: model.BasisReported, Status: model.StatusActive, Evidence: []model.EvidenceRef{{Span: &span}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.BuildBeliefIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical}); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.BuildBeliefIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefVector}); err != nil {
		t.Fatal(err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err = e.run("evidence", "build", "--space", "personal", "--progress", "never", "--embedding-config", cfg); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		method string
		params any
		args   []string
	}{
		{"memory.recall", model.RecallRequest{SpaceID: "personal", Queries: []string{"kingfisher"}}, []string{"memory", "recall", "--embedding-config", cfg}},
		{"memory.evidence", model.EvidenceRequest{Ref: receipt.Ref}, []string{"memory", "evidence"}},
		{"evidence.open", span, []string{"evidence", "open"}},
		{"evidence.search", map[string]any{"space_id": "personal", "query": "зимородок", "quotes": true, "max_items": 8}, []string{"evidence", "search", "--space", "personal", "--query", "зимородок", "--max-items", "8", "--quotes", "--embedding-config", cfg}},
	}
	var input, output bytes.Buffer
	var want []any
	for i, tc := range cases {
		args := append([]string{}, tc.args...)
		if tc.method == "memory.recall" || tc.method == "evidence.search" {
			args = append(args, "--rerank-config", rr)
		}
		if tc.method != "evidence.search" {
			args = append(args, "--request", toolRequest(t, e.dir, tc.params))
		}
		raw, _, err := e.run(args...)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err = json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		if tc.method != "evidence.search" {
			v = v.(map[string]any)["result"]
		}
		if tc.method == "memory.recall" || tc.method == "evidence.search" {
			coverage := v.(map[string]any)["coverage"].(map[string]any)
			if coverage["strategy"] != "rerank-v1" || coverage["rerank"].(map[string]any)["status"] != "ok" {
				t.Fatal("semantic default", v)
			}
		}
		want = append(want, v)
		params, _ := json.Marshal(tc.params)
		if err = encode(&input, readRequest{ID: int64(i + 1), Method: tc.method, Params: params}); err != nil {
			t.Fatal(err)
		}
	}
	// A failed request must not echo its payload or desynchronize the next call.
	input.WriteString("{\"id\":5,\"method\":\"PRIVATE\",\"params\":{}}\n{\"id\":6,\"method\":\"evidence.open\",\"params\":{\"PRIVATE\":1}}\n")
	before := storeBytes(t, e.data)
	if err = runServe(ctx, io.NopCloser(&input), &output, e.data, commandOptions{timeout: time.Second, rerankConfig: rr}, emb); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "PRIVATE") {
		t.Fatal("payload echoed")
	}
	d := json.NewDecoder(&output)
	var ready map[string]string
	if d.Decode(&ready) != nil || ready["ready"] != "minerva-read/1" {
		t.Fatalf("ready %+v", ready)
	}
	for i, w := range want {
		var res struct {
			ID     int64
			Result any
			Error  string
		}
		if err = d.Decode(&res); err != nil || res.ID != int64(i+1) || res.Error != "" || !reflect.DeepEqual(w, res.Result) {
			t.Fatalf("%s: got %+v err %v want %+v", cases[i].method, res, err, w)
		}
	}
	for i := int64(5); i <= 6; i++ {
		var res readResponse
		if d.Decode(&res) != nil || res.ID != i || res.Error != "invalid" {
			t.Fatalf("refusal %+v", res)
		}
	}
	// The fixture has one conversation: native scoped dense must preserve the
	// existing quoted result while accepting the same source handle as navigation.
	input.Reset()
	output.Reset()
	params, _ := json.Marshal(map[string]any{"space_id": "personal", "query": "зимородок", "quotes": true, "max_items": 8,
		"scope": model.SourceScope{Source: &page.Results[0].Ref}})
	if err = encode(&input, readRequest{ID: 1, Method: "evidence.search", Params: params}); err != nil {
		t.Fatal(err)
	}
	if err = runServe(ctx, io.NopCloser(&input), &output, e.data, commandOptions{timeout: time.Second, rerankConfig: rr}, emb); err != nil {
		t.Fatal(err)
	}
	d = json.NewDecoder(&output)
	if err = d.Decode(&ready); err != nil {
		t.Fatal(err)
	}
	var scoped struct {
		Result any
		Error  string
	}
	if err = d.Decode(&scoped); err != nil || scoped.Error != "" || !reflect.DeepEqual(scoped.Result, want[3]) {
		t.Fatal("scoped stdio quote parity", scoped, err)
	}
	if !reflect.DeepEqual(before, storeBytes(t, e.data)) {
		t.Fatal("read session changed store")
	}
}

func TestServeReleasesWriterLock(t *testing.T) {
	for _, cancelIdle := range []bool{false, true} {
		t.Run(map[bool]string{false: "eof", true: "cancel"}[cancelIdle], func(t *testing.T) {
			e := newEvEnv(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			in, send := io.Pipe()
			out, receive := io.Pipe()
			defer out.Close()
			defer receive.Close()
			defer send.Close()
			done := make(chan error, 1)
			go func() {
				defer receive.Close()
				done <- runServe(ctx, in, receive, e.data, commandOptions{timeout: time.Second}, nil)
			}()
			var ready map[string]string
			if err := json.NewDecoder(out).Decode(&ready); err != nil {
				t.Fatal(err)
			}
			if writer, err := minerva.Open(context.Background(), e.data); err == nil {
				writer.Close()
				t.Fatal("writer opened during session")
			}
			if cancelIdle {
				cancel()
			} else {
				send.Close()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("idle session did not close")
			}
			writer, err := minerva.Open(context.Background(), e.data)
			if err != nil {
				t.Fatal(err)
			}
			writer.Close()
		})
	}
}
