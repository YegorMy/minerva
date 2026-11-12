package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"aluna/minerva"
	"aluna/minerva/extractcfg"
	"aluna/minerva/extraction/segment"
	"aluna/minerva/model"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

func TestOfflineOwnerPlanCountsExactWindowsAndNeverCallsProvider(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "store")
	outDir := filepath.Join(dir, "plan")
	sourceText := strings.Repeat("PRIVATE_SYNTHETIC_я ", 1500)
	raw := fmt.Sprintf(`[{"conversation_id":"synthetic","current_node":"n1","mapping":{"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":1000,"content":{"content_type":"text","parts":[%q]}},"parent":null,"children":[]}}}]`, sourceText)
	export := filepath.Join(dir, "export")
	if err := os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(export, "conversations.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.Open(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := svc.ImportPath(context.Background(), model.Auth{Principal: "local-owner", Owner: true, Writable: true}, "chatgpt", "chatgpt-web", "owner", export)
	if err != nil || receipt.Created == 0 {
		t.Fatalf("import %+v %v", receipt, err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); http.Error(w, "must not call", 500) }))
	defer server.Close()
	runnerPath := filepath.Join(dir, "runner.json")
	profileRaw := []byte(fmt.Sprintf(`{"provider":"openai-compatible","base_url":%q,"model":"gpt-6-luna","model_revision":"test","token_limit_param":"max_completion_tokens","reasoning_effort":"high","max_output_tokens":16000,"schema_mode":"native","api_key_env":"SHOULD_NEVER_BE_READ"}`, server.URL+"/v1"))
	t.Setenv("SHOULD_NEVER_BE_READ", "")
	settings, err := runnerconfig.Parse(profileRaw)
	if err != nil {
		t.Fatal(err)
	}
	be, err := runnerconfig.New(settings, runnerconfig.Options{LookupEnv: func(string) (string, bool) { return "fake", true }})
	if err != nil {
		t.Fatal(err)
	}
	priceRaw := []byte(fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":100000000000,"output":500000000000,"cache_read":10000000000,"cache_write":125000000000},"reserve":{"pico_per_call":16704000000,"applies_when":{"max_input_bytes":69632,"max_output_tokens":16000}}}]}`, model.RunnerProfileDigest(be.Profile())))
	pricePath := filepath.Join(dir, "price.json")
	promptPath := filepath.Join(dir, "prompt.txt")
	for path, b := range map[string][]byte{runnerPath: profileRaw, pricePath: priceRaw, promptPath: []byte("Extract synthetic facts in Europe/Moscow.")} {
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	args := []string{"--data", data, "--export", export, "--runner-config", runnerPath, "--price-table", pricePath, "--prompt", promptPath, "--out", outDir}
	if err = execute(args, &out); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || strings.Contains(out.String(), "PRIVATE_SYNTHETIC") {
		t.Fatal("provider called or source leaked")
	}
	var p plan
	if err = json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.ImportWarningTotal != receipt.Warnings || p.ImportWarnings["schema_supported"] != 1 {
		t.Fatal("warning counts differ from import")
	}
	if len(p.Conversations) != 1 || p.TextBytes != len(sourceText) || p.Windows < 2 || len(p.Parallel) != 4 || p.BindingSHA == "" || p.EstimatedUSD == "0" {
		t.Fatalf("bad counts %+v", p)
	}
	// Independent canonical source read matches the same segment contract used by Driver.
	ro, err := minerva.OpenReadOnly(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	page, err := ro.SearchSources(context.Background(), model.Auth{Principal: "local-owner", Owner: true}, model.SearchQuery{SpaceID: "owner", Text: "PRIVATE_SYNTHETIC", Limit: 1})
	if err != nil || len(page.Results) != 1 {
		t.Fatalf("source %v %v", page, err)
	}
	event, err := ro.OpenSource(context.Background(), model.Auth{Principal: "local-owner", Owner: true}, page.Results[0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	quote := segment.Part{EventID: event.ID, Revision: event.Revision, Role: event.Role, Time: model.WireTime(event.OccurredAt), Text: []byte(sourceText)}
	span, err := ro.OpenSpan(context.Background(), model.Auth{Principal: "local-owner", Owner: true}, model.SpanRef{EventID: event.ID, Revision: event.Revision, End: len(sourceText)})
	if err != nil {
		t.Fatal(err)
	}
	cut, err := segment.Build(span.ContextID, []segment.Part{quote}, 16000)
	if err != nil {
		t.Fatal(err)
	}
	if len(cut.Segments) != p.Windows {
		t.Fatal("count differs from segmenter")
	}
	wireBytes := 0
	for i, sg := range cut.Segments {
		wireBytes += len(sg.Wire)
		if digest(sg.Wire) != p.Conversations[0].WindowSHA[i] {
			t.Fatal("window wire differs")
		}
	}
	if wireBytes != p.WireBytes {
		t.Fatal("wire byte count differs")
	}
	if err = ro.Close(); err != nil {
		t.Fatal(err)
	}
	cfgRaw, err := os.ReadFile(filepath.Join(outDir, "extract-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := extractcfg.Parse(cfgRaw, extractcfg.Env{ReadFile: os.ReadFile, Profile: func(string) (runner.Profile, error) { return be.Profile(), nil }})
	if err != nil || parsed.Config.ID() != p.ConfigID {
		t.Fatalf("config pin %v", err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "minerva.db")+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{"extraction_jobs", "extraction_attempts", "extraction_ledgers", "extraction_ledger"} {
		var n int
		if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("paid state %s n=%d %v", table, n, err)
		}
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM extraction_time_binding WHERE active=1").Scan(&n); err != nil || n != 1 {
		t.Fatal("binding missing")
	}
	for _, name := range []string{"PLAN.json", "scope.txt", "extract-config.json", "instructions.txt", "schema.json"} {
		if info, err := os.Stat(filepath.Join(outDir, name)); err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("output permissions")
		}
	}
	if execute(args, &out) == nil {
		t.Fatal("existing output overwritten")
	}
}

func TestOwnerPlanHelpIsSideEffectFree(t *testing.T) {
	for _, help := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := execute([]string{help}, &out); err != nil || !strings.Contains(out.String(), "No model calls") {
			t.Fatalf("help %v %s", err, out.String())
		}
	}
}
