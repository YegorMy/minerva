package ownerplan

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/evalkit/framing"
	"github.com/YegorMy/minerva/extractcfg"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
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
		if err := execute([]string{help}, &out); err != nil || !strings.Contains(out.String(), "No model calls") || !strings.Contains(out.String(), "--provider") || !strings.Contains(out.String(), "openai-batch") || !strings.Contains(out.String(), "--framing") {
			t.Fatalf("help %v %s", err, out.String())
		}
	}
}

// mixedFixture imports one synthetic ChatGPT export (origin chatgpt-web) and one synthetic Claude
// session (origin mac) into the same space and writes runner/price/prompt files for the given
// runner provider. It returns the common args without provider flags and the plan directory.
func mixedFixture(t *testing.T, runnerProvider string) (args []string, planDir string) {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, "store")
	export := filepath.Join(dir, "export")
	proj := filepath.Join(dir, "claude", "projects", "p")
	for _, d := range []string{export, proj} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	chat := `[{"conversation_id":"gpt1","current_node":"n1","mapping":{"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":1763000000,"content":{"content_type":"text","parts":["synthetic chatgpt text"]}},"parent":null,"children":[]}}}]`
	cc := `{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-11-10T09:00:00Z","message":{"role":"user","content":"synthetic claude text"}}` + "\n"
	for p, b := range map[string]string{filepath.Join(export, "conversations.json"): chat, filepath.Join(proj, "s1.jsonl"): cc} {
		if err := os.WriteFile(p, []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := minerva.Open(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	if _, err = svc.ImportPath(context.Background(), auth, "chatgpt", "chatgpt-web", "owner", export); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ImportPath(context.Background(), auth, "claude", "mac", "owner", filepath.Join(dir, "claude")); err != nil {
		t.Fatal(err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	const profile = `{"provider":%q,"base_url":"https://example.invalid/v1","model":"gpt-6-luna","model_revision":"test","token_limit_param":"max_completion_tokens","reasoning_effort":"high","max_output_tokens":16000,"schema_mode":"native","api_key_env":"UNUSED"}`
	// Resolve the actual provider so Batch keeps its separate profile and tariff.
	settings, err := runnerconfig.Parse([]byte(fmt.Sprintf(profile, runnerProvider)))
	if err != nil {
		t.Fatal(err)
	}
	be, err := runnerconfig.New(settings, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "fake", true }})
	if err != nil {
		t.Fatal(err)
	}
	priceRaw := fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":100000000000,"output":500000000000,"cache_read":10000000000,"cache_write":125000000000},"reserve":{"pico_per_call":16704000000,"applies_when":{"max_input_bytes":69632,"max_output_tokens":16000}}}]}`, model.RunnerProfileDigest(be.Profile()))
	files := map[string]string{"runner.json": fmt.Sprintf(profile, runnerProvider), "price.json": priceRaw, "prompt.txt": "Extract synthetic facts."}
	for name, b := range files {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	planDir = filepath.Join(dir, "plan")
	return []string{"--data", data, "--runner-config", filepath.Join(dir, "runner.json"), "--price-table", filepath.Join(dir, "price.json"), "--prompt", filepath.Join(dir, "prompt.txt"), "--out", planDir}, planDir
}

func runPlan(t *testing.T, args []string) plan {
	t.Helper()
	var out bytes.Buffer
	if err := execute(args, &out); err != nil {
		t.Fatal(err)
	}
	var p plan
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOwnerPlanSelectsClaudeWithoutExportAndSkipsChatGPT(t *testing.T) {
	args, planDir := mixedFixture(t, "openai-compatible")
	p := runPlan(t, append(args, "--provider", "claude", "--origin", "mac"))
	if p.Provider != "claude" || p.ConversationCount != 1 || len(p.Conversations) != 1 || p.Windows != 1 || p.VisibleBytes != len("synthetic claude text") {
		t.Fatalf("bad selection %+v", p)
	}
	if p.EventTimePrecision["instant"] != 1 || len(p.ImportWarnings) != 0 {
		t.Fatalf("precision %v warnings %v", p.EventTimePrecision, p.ImportWarnings)
	}
	cfg, err := os.ReadFile(filepath.Join(planDir, "extract-config.json"))
	if err != nil || !strings.Contains(string(cfg), `"source_namespace": "owner-claude"`) {
		t.Fatalf("namespace %v %s", err, cfg)
	}
}

func TestOwnerPlanChatGPTStillRequiresExport(t *testing.T) {
	args, _ := mixedFixture(t, "openai-compatible")
	if err := execute(args, &bytes.Buffer{}); err == nil {
		t.Fatal("chatgpt accepted without --export")
	}
}

func TestOwnerPlanAcceptsOpenAIBatchRunner(t *testing.T) {
	args, _ := mixedFixture(t, "openai-batch")
	p := runPlan(t, append(args, "--provider", "claude", "--origin", "mac"))
	if p.Windows != 1 || p.ProfileID == "" {
		t.Fatalf("bad plan %+v", p)
	}
}

func TestOwnerPlanFramingNoneOmitsLMEFraming(t *testing.T) {
	args, planDir := mixedFixture(t, "openai-compatible")
	args = append(args, "--provider", "claude", "--origin", "mac")
	if err := execute(append(append([]string{}, args...), "--framing", "bogus"), &bytes.Buffer{}); err == nil {
		t.Fatal("bad framing accepted")
	}
	p := runPlan(t, append(args, "--framing", "none"))
	got, err := os.ReadFile(filepath.Join(planDir, "instructions.txt"))
	if err != nil || p.Framing != "none" || strings.Contains(string(got), framing.LME) || string(got) != "Extract synthetic facts.\n"+extraction.QuoteRules {
		t.Fatalf("instructions %v framing %q %q", err, p.Framing, got)
	}
}

func TestOwnerPlanUnsettledOtherProviderDoesNotBlockSelected(t *testing.T) {
	args, _ := mixedFixture(t, "openai-compatible")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(args[1], "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE import_runs SET status='failed' WHERE provider='claude' AND origin='mac'"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(filepath.Dir(args[1]), "export")
	ok := runPlan(t, append(append([]string{}, args...), "--provider", "chatgpt", "--export", export))
	if ok.ConversationCount != 1 {
		t.Fatalf("chatgpt plan %+v", ok)
	}
	other := append(append([]string{}, args[:len(args)-2]...), "--out", filepath.Join(t.TempDir(), "p2"), "--provider", "claude", "--origin", "mac")
	err = execute(other, &bytes.Buffer{})
	if !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("claude plan err %v", err)
	}
}

func TestOwnerPlanReportsIncompleteSourcesWithoutDiscardingReadableOnes(t *testing.T) {
	args, _ := mixedFixture(t, "openai-batch")
	broken := filepath.Join(t.TempDir(), "broken.jsonl")
	raw := fmt.Sprintf(`{"type":"user","uuid":"broken","parentUuid":"missing","sessionId":"broken","timestamp":%q,"message":{"role":"user","content":"synthetic incomplete session"}}`+"\n", time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(broken, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.Open(context.Background(), args[1])
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.ImportPath(context.Background(), model.Auth{Principal: "local-owner", Owner: true, Writable: true}, "claude", "mac", "owner", broken)
	if closeErr := svc.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	// A missing runtime parent does not discard the recorded Claude dialogue.
	historyArgs := append([]string{}, args...)
	historyArgs[len(historyArgs)-1] = filepath.Join(t.TempDir(), "history-plan")
	history := runPlan(t, append(historyArgs, "--provider", "claude", "--origin", "mac"))
	if history.ConversationCount != 2 || history.Windows != 2 || len(history.SkippedSources) != 0 {
		t.Fatalf("recorded history was skipped: %+v", history)
	}
	// A missing current body is genuinely incomplete: it must still be reported,
	// while the other conversation remains usable. Only this synthetic DB changes.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(args[1], "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`UPDATE events SET current_revision=current_revision+1 WHERE id IN (
 SELECT event_id FROM event_revisions WHERE json_extract(body,'$.external_id')='claude:event:broken')`)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatal("incomplete fixture did not change one event", n, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	p := runPlan(t, append(args, "--provider", "claude", "--origin", "mac"))
	if p.ConversationCount != 1 || p.Windows != 1 || len(p.SkippedSources) != 1 || p.SkippedSources[0].Reason != model.ReasonSourceIncomplete {
		t.Fatalf("coverage conversations=%d windows=%d skipped=%+v", p.ConversationCount, p.Windows, p.SkippedSources)
	}
}
