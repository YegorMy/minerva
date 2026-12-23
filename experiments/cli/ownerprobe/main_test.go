package ownerprobe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

func TestHelpNeverOpensWorkspace(t *testing.T) {
	for _, h := range []string{"--help", "-h"} {
		var out bytes.Buffer
		p := filepath.Join(t.TempDir(), "absent")
		if e := execute(context.Background(), []string{"--workspace", p, h}, &out); e != nil || !strings.Contains(out.String(), "applies NO canonical facts") {
			t.Fatal(e, out.String())
		}
		if _, e := os.Stat(p); !os.IsNotExist(e) {
			t.Fatal("help wrote workspace")
		}
	}
}

func TestIsolatedExtractionAndJudgeAreDurableAndReplayWithoutCalls(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
			t.Error(e)
		}
		content := `{"schema_version":"extraction-output/1","items":[]}`
		if strings.Contains(req.Messages[0].Content, "You audit a memory extractor") {
			content = `{"overall":"no_facts_expected","items":[],"missing_facts":[],"summary":"Synthetic fixture has no durable facts."}`
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": content}}}, "usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 10, "prompt_tokens_details": map[string]int{"cached_tokens": 0, "cache_write_tokens": 0}}})
	}))
	defer server.Close()
	ws := t.TempDir()
	now := time.Now().UTC()
	snap := snapshot{Version: "owner-probe/1", ParentPlan: strings.Repeat("a", 64)}
	for i := 0; i < 10; i++ {
		sl := model.WindowSlice{Alias: "a", EventID: fmt.Sprintf("synthetic-%d", i), EventRevision: 1, Start: 0, End: 9, PartSHA256: strings.Repeat("d", 64), OccurredAt: &now}
		snap.Items = append(snap.Items, item{Index: i, Work: model.WorkEpoch{WorkKey: strings.Repeat("b", 64), Epoch: 1}, Home: "synthetic-context", Window: model.WindowRef{Slices: []model.WindowSlice{sl}}, Texts: []string{"synthetic"}, Request: runner.Request{Instructions: "Synthetic extraction", Input: `{"synthetic":true}`, Schema: []byte(`{"type":"object","properties":{"schema_version":{"type":"string"},"items":{"type":"array","items":{"type":"object","properties":{},"required":[],"additionalProperties":false}}},"required":["schema_version","items"],"additionalProperties":false}`), Limits: runner.Limits{MaxInputBytes: 24576, MaxOutputBytes: 1 << 20, MaxOutputTokens: 16000}}})
	}
	if e := save(filepath.Join(ws, "snapshot.json"), snap); e != nil {
		t.Fatal(e)
	}
	settings := runnerconfig.Settings{Provider: runnerconfig.ProviderOpenAICompatible, BaseURL: server.URL, Model: "synthetic-model", ModelRevision: "synthetic", MaxOutputTokens: 16000, SchemaMode: runner.SchemaModeNative, APIKeyEnv: "PROBE_TEST_KEY"}
	t.Setenv("PROBE_TEST_KEY", "synthetic-key")
	be, e := runnerconfig.New(settings, runnerconfig.Options{})
	if e != nil {
		t.Fatal(e)
	}
	cfg := filepath.Join(ws, "runner.json")
	price := filepath.Join(ws, "price.json")
	if e = save(cfg, settings); e != nil {
		t.Fatal(e)
	}
	priceRaw := fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":100000000000,"output":500000000000,"cache_read":10000000000,"cache_write":125000000000},"reserve":{"pico_per_call":40768000000,"applies_when":{"max_input_bytes":262144,"max_output_tokens":16000}}}]}`, model.RunnerProfileDigest(be.Profile()))
	if e = os.WriteFile(price, []byte(priceRaw), 0600); e != nil {
		t.Fatal(e)
	}
	base := []string{"--workspace", ws, "--runner-config", cfg, "--price-table", price}
	extract := append(append([]string{}, base...), "--phase", "extract", "--run-dir", filepath.Join(ws, "extract"), "--max-usd", "0.45")
	var out bytes.Buffer
	if e = execute(context.Background(), append(extract, "--dry-run"), &out); e != nil {
		t.Fatal(e)
	}
	if calls.Load() != 0 {
		t.Fatal("dry-run called provider")
	}
	if _, e = os.Stat(filepath.Join(ws, "extract")); !os.IsNotExist(e) {
		t.Fatal("dry-run wrote DB")
	}
	for i := 0; i < 2; i++ {
		out.Reset()
		if e = execute(context.Background(), extract, &out); e != nil {
			t.Fatal(e)
		}
	}
	if calls.Load() != 10 {
		t.Fatal("extraction replay sent duplicate calls", calls.Load())
	}
	var report stageReport
	if e = readJSON(filepath.Join(ws, "extract", "REPORT.json"), &report); e != nil || report.States["accepted"] != 10 {
		t.Fatal("extract report", e, report.States)
	}
	for _, w := range report.Windows {
		if w.MappingError != "" || w.Mapping == nil {
			t.Fatal("product validation did not run", w.MappingError)
		}
	}
	judge := append(append([]string{}, base...), "--phase", "judge", "--run-dir", filepath.Join(ws, "judges", "v1"), "--max-usd", "0.55", "--prompt", "judge-prompt.txt", "--schema", "judge-schema.json")
	for i := 0; i < 2; i++ {
		out.Reset()
		if e = execute(context.Background(), judge, &out); e != nil {
			t.Fatal(e)
		}
	}
	if calls.Load() != 20 {
		t.Fatal("judge replay regenerated extraction or judge", calls.Load())
	}
	if e = readJSON(filepath.Join(ws, "judges", "v1", "REPORT.json"), &report); e != nil || report.JudgeCounts["valid_windows"] != 10 {
		t.Fatal("judge report", e, report.JudgeCounts)
	}
	p := filepath.Join(ws, "changed-prompt.txt")
	os.WriteFile(p, []byte("Changed synthetic judge"), 0600)
	changed := append([]string{}, judge...)
	for i := range changed {
		if changed[i] == "judge-prompt.txt" {
			changed[i] = p
		}
	}
	if e = execute(context.Background(), changed, &out); e == nil {
		t.Fatal("changed judge reused frozen run")
	}
	if calls.Load() != 20 {
		t.Fatal("identity drift paid")
	}
	db, e := rundb.OpenReadOnly(filepath.Join(ws, "extract"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	scopes, _ := db.Scopes()
	ex, e := db.Exposure(scopes[0])
	if e != nil || ex.OpenReservePico != 0 || ex.UnknownReservePico != 0 || ex.SettledPico <= 0 {
		t.Fatal("money not settled", ex, e)
	}
	if strings.Contains(out.String(), "Synthetic fixture has") {
		t.Fatal("stdout exposed model output")
	}
}

func TestJudgeCannotScoreMissingDuplicateOrUngroundedIDs(t *testing.T) {
	sl := model.WindowSlice{Alias: "a", EventID: "synthetic", EventRevision: 1, Start: 0, End: 9}
	it := item{Window: model.WindowRef{Slices: []model.WindowSlice{sl}}, Texts: []string{"synthetic"}}
	tsk := task{Item: it, Request: runner.Request{Input: string(raw(judgeInput{json.RawMessage(`{}`), json.RawMessage(`{"schema_version":"extraction-output/1","items":[{"local_id":"f1"}]}`)}))}}
	good := judgeOutput{Items: []judgeFact{{LocalID: "f1", Verdict: "supported", Evidence: []extraction.ItemEvidence{{Alias: "a", Quote: "synthetic"}}}}}
	if _, e := checkJudge(tsk, raw(good)); e != nil {
		t.Fatal(e)
	}
	for _, bad := range []judgeOutput{{}, {Items: append(good.Items, good.Items...)}, {Items: []judgeFact{{LocalID: "f2", Evidence: good.Items[0].Evidence}}}, {Items: []judgeFact{{LocalID: "f1", Evidence: []extraction.ItemEvidence{{Alias: "a", Quote: "invented"}}}}}} {
		if _, e := checkJudge(tsk, raw(bad)); e == nil {
			t.Fatal("invalid judge accepted")
		}
	}
}
