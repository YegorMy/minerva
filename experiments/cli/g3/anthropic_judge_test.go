package g3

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
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/g3fx"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

// Slice C: the G3 judge on the Anthropic Messages API, funded from the separate Anthropic
// ledger. The Messages API is an httptest server on loopback; the key is a fake set with
// t.Setenv; the real host is never contacted.

const fakeKey = "test-dummy-anthropic-key-0000"

type g3World struct {
	dir, runDir, g3Ledger string
	suiteArgs             []string
	rawSrc                *g3fx.Source
}

// newG3World runs the fake pipeline up to and including the answer stage (30 accepted answers)
// against the G3 $40 ledger.
func newG3World(t *testing.T) *g3World {
	t.Helper()
	dir := t.TempDir()
	emb, rr := embedServer(t), rerankServer(t)
	embCfg, rrCfg := filepath.Join(dir, "emb.json"), filepath.Join(dir, "rr.json")
	writeFile(t, embCfg, map[string]any{"provider": "openai-compatible", "base_url": emb.URL + "/v1", "model": "m", "model_revision": "r", "dimensions": 8, "normalized": true, "tokenizer": "t", "max_tokens": 8192, "max_input_runes": 4000})
	writeFile(t, rrCfg, map[string]any{"provider": "omlx", "base_url": rr.URL + "/v1", "model": "m", "model_revision": "r;omlx:0.7.2", "tokenizer": "t",
		"tokenizer_revision": "tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d", "tokenizer_limit": 8192, "max_pair_tokens": 8192})
	rawSrc := g3fx.NewSource(t, g3fx.DemoConvs())
	var convIDs []string
	for _, id := range rawSrc.ConvID {
		convIDs = append(convIDs, id)
	}
	items := g3fx.DefaultItems()
	sp := rawSrc.Span("m1")
	for i := range items {
		items[i].Support = [][]g3fx.SupportSpan{}
		if items[i].Answerability == "answerable" {
			items[i].Support = [][]g3fx.SupportSpan{{{EventID: sp.EventID, Revision: sp.Revision, PartIndex: sp.PartIndex, Start: sp.Start, End: sp.End, PartSHA256: string(ident.HashBytes([]byte(rawSrc.Text["m1"])))}}}
		}
	}
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convIDs, Items: items})
	extFile := filepath.Join(dir, "extraction.json")
	writeFile(t, extFile, map[string]any{"config_id": "cfg-terra", "job_id": "job-1", "report_sha256": strings.Repeat("ab", 32), "holes": 0, "plan_unknown": false})
	common := func(cmd, storeDir, cell string) []string {
		return []string{cmd, "--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA), "--store", storeDir, "--space", g3fx.Space,
			"--cell", cell, "--embedding", embCfg, "--reranker", rrCfg}
	}
	runDir := filepath.Join(dir, "run")
	idList := indexAndRetrieveAll(t, dir, common, extFile, rawSrc, runDir)
	profFile, resFile, ledger := filepath.Join(dir, "luna-high.json"), filepath.Join(dir, "answer-reserve.json"), filepath.Join(dir, "g3-ledger.jsonl")
	writeFile(t, profFile, answerSettings())
	sb, _ := os.ReadFile(profFile)
	prof, err := profileFromSettings(sb)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, resFile, reserveDoc(t, prof))
	suiteArgs := []string{"--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA)}
	planArgs := append(append([]string{}, suiteArgs...), "--identity", idList, "--run", runDir, "--profile", profFile, "--reserve", resFile)
	if _, _, err := exec(append(append([]string{"answer", "seal"}, planArgs...), "--ledger", ledger)...); err != nil {
		t.Fatal(err)
	}
	old := newAnswerBackend
	newAnswerBackend = func([]byte, bool) (runner.Backend, error) { return &recording{p: prof}, nil }
	defer func() { newAnswerBackend = old }()
	runArgs := append(append([]string{}, suiteArgs...), "--run", runDir, "--profile", profFile, "--reserve", resFile, "--ledger", ledger)
	if _, stderr, err := exec(append([]string{"answer", "run"}, runArgs...)...); err != nil {
		t.Fatalf("answer run: %v %s", err, stderr)
	}
	return &g3World{dir: dir, runDir: runDir, g3Ledger: ledger, suiteArgs: suiteArgs, rawSrc: rawSrc}
}

var blindRE = regexp.MustCompile(`\\?"blind_id\\?"\s*:\s*\\?"(b-[0-9a-f]+|syn[0-9]+)`)

// fakeMessagesAPI stands in for POST /v1/messages. onPost sees the 1-based number of the request
// and may cancel a context; refuse(blind) says which blind ids get an early free refusal.
type fakeMessagesAPI struct {
	srv     *httptest.Server
	posts   atomic.Int64
	mu      sync.Mutex
	bodies  [][]byte
	onPost  func(n int64)
	refuse  func(blind string) bool
	verdict func(blind string) string // optional: the verdict to answer with
	badKey  atomic.Int64
}

func newFakeMessagesAPI(t *testing.T) *fakeMessagesAPI {
	t.Helper()
	f := &fakeMessagesAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := f.posts.Add(1)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		if r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "Bearer "+fakeKey {
			f.badKey.Add(1)
			w.WriteHeader(401)
			return
		}
		if f.onPost != nil {
			f.onPost(n)
		}
		blind := ""
		if m := blindRE.FindSubmatch(body); m != nil {
			blind = string(m[1])
		}
		reply := map[string]any{"id": "msg_fake", "type": "message", "role": "assistant", "model": "claude-haiku-5-5", "stop_sequence": nil}
		if f.refuse != nil && f.refuse(blind) {
			reply["stop_reason"] = "refusal"
			reply["content"] = []any{}
			reply["stop_details"] = map[string]any{"type": "refusal", "category": "cyber", "explanation": "x"}
			reply["usage"] = map[string]any{"input_tokens": 700, "output_tokens": 0, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
		} else {
			v := "yes"
			if blind != "" && blind[len(blind)-1] >= '8' {
				v = "no"
			}
			if f.verdict != nil {
				v = f.verdict(blind)
			}
			reply["stop_reason"] = "end_turn"
			reply["content"] = []any{map[string]any{"type": "text", "text": `{"explanation":"synthetic","verdict":"` + v + `"}`}}
			reply["usage"] = map[string]any{"input_tokens": 700, "output_tokens": 40, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
		}
		b, _ := json.Marshal(reply)
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func lineCount(path string) int {
	b, _ := os.ReadFile(path)
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

func grepTree(t *testing.T, root, needle string) []string {
	t.Helper()
	var hits []string
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			if b, e := os.ReadFile(p); e == nil && bytes.Contains(b, []byte(needle)) {
				hits = append(hits, p)
			}
		}
		return nil
	})
	return hits
}

// parsedReport is the part of the settled report these tests read.
type parsedReport struct {
	Attribution struct {
		Total   int64 `json:"total_attributed_pico"`
		Charged int64 `json:"charged_to_g3_budget_pico"`
		By      map[string]struct {
			Settled int64 `json:"SettledPico"`
			Unknown int64 `json:"UnknownReservePico"`
			Open    int64 `json:"OpenReservePico"`
		} `json:"by_funding"`
	} `json:"attribution"`
	Scopes []struct {
		Scope   string `json:"scope"`
		Funding string `json:"funding_source"`
		State   string `json:"allocation_state"`
		Settled int64  `json:"settled_pico"`
		Unknown int64  `json:"unknown_reserve_pico"`
	} `json:"scopes"`
}

func TestAnthropicJudgeFakeEndToEndAdmissionSettleRestartReport(t *testing.T) {
	w := newG3World(t)
	api := newFakeMessagesAPI(t)

	// the judge profile: the exact bytes are the judge identity; the key is only a variable name
	jprof := filepath.Join(w.dir, "haiku-api.json")
	writeFile(t, jprof, map[string]any{"provider": "anthropic", "base_url": api.srv.URL, "model": "claude-haiku-5-5", "reasoning_effort": "medium",
		"schema_mode": "native", "max_output_tokens": 8192, "api_key_env": "MINERVA_ANTHROPIC_API_KEY"})
	jb, _ := os.ReadFile(jprof)
	prof, err := profileFromSettings(jb)
	if err != nil || prof.Kind != "anthropic" || prof.Model != "claude-haiku-5-5" {
		t.Fatalf("anthropic judge profile: %+v %v", prof, err)
	}
	entry, err := pricetable.AnthropicEntryJSON(model.RunnerProfileDigest(prof), prof.Model, 128<<10, int64(prof.MaxOutputTokens))
	if err != nil {
		t.Fatal(err)
	}
	ptFile := filepath.Join(w.dir, "price-table.json")
	if err := os.WriteFile(ptFile, []byte(`{"version":"price-table/2","entries":[`+string(entry)+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reserve, _ := pricetable.HardReservePico(prof.Model, int64(prof.MaxOutputTokens))

	keyFile, o2Out := filepath.Join(w.dir, "blind.key"), filepath.Join(w.dir, "o2-out")
	// an API judge cannot be planned without its price table: the binding is part of the plan
	if _, _, err := exec(append(append([]string{"judge", "export-blind"}, w.suiteArgs...), "--run", w.runDir, "--judge-profile", jprof, "--key-file", keyFile, "--create-key", "--out", filepath.Join(w.dir, "no-pt"))...); err == nil {
		t.Fatal("export-blind of an API judge without --price-table")
	}
	if _, err := os.Stat(keyFile); err == nil {
		t.Fatal("a refused export created the blind key")
	}
	if _, _, err := exec(append(append([]string{"judge", "export-blind"}, w.suiteArgs...), "--run", w.runDir, "--judge-profile", jprof, "--price-table", ptFile, "--key-file", keyFile, "--create-key", "--out", filepath.Join(w.dir, "blind-out"))...); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := exec(append(append([]string{"o2", "export"}, w.suiteArgs...), "--run", w.runDir, "--judge-profile", jprof, "--price-table", ptFile, "--key-file", keyFile,
		"--store", w.rawSrc.Dir, "--space", g3fx.Space, "--n", "6", "--out", o2Out)...); err != nil {
		t.Fatalf("o2 export: %v %s %s", err, out, stderr)
	}
	jplan := filepath.Join(o2Out, "private", "JUDGE-PLAN.json")
	pb, _ := os.ReadFile(jplan)
	if !strings.Contains(string(pb), `"Pricing"`) || !strings.Contains(string(pb), `"SemanticProfileDigest"`) {
		t.Fatal("the judge plan carries no pricing binding")
	}
	blind, _ := os.ReadFile(filepath.Join(o2Out, "blind-packets.jsonl"))
	for _, leak := range []string{"anthropic", "claude", "haiku", "MINERVA_ANTHROPIC"} {
		if strings.Contains(strings.ToLower(string(blind)), strings.ToLower(leak)) {
			t.Fatalf("blind export leaks %q", leak)
		}
	}

	anthLedger := filepath.Join(w.dir, "anthropic-budget", "ledger.jsonl")
	if err := os.MkdirAll(filepath.Dir(anthLedger), 0o700); err != nil {
		t.Fatal(err)
	}
	base := append(append([]string{}, w.suiteArgs...), "--run", w.runDir, "--judge-profile", jprof, "--key-file", keyFile, "--price-table", ptFile, "--allow-hosted", "--concurrency", "1")
	fund := []string{"--funding", "anthropic", "--anthropic-ledger", anthLedger, "--max-usd", "10"}
	run := func(sub string, extra ...string) (string, string, error) {
		return exec(append(append(append([]string{"judge", sub}, base...), fund...), extra...)...)
	}

	// local validation comes first: nothing is written, nothing is sent, the key is not looked up
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", "")
	bad := map[string][]string{
		"no funding flags":      append([]string{"judge", "run"}, base...),
		"no ledger":             append(append([]string{"judge", "run"}, base...), "--funding", "anthropic", "--max-usd", "10"),
		"no max-usd":            append(append([]string{"judge", "run"}, base...), "--funding", "anthropic", "--anthropic-ledger", anthLedger),
		"over the credit":       append(append([]string{"judge", "run"}, base...), "--funding", "anthropic", "--anthropic-ledger", anthLedger, "--max-usd", "101"),
		"below one reserve":     append(append([]string{"judge", "run"}, base...), "--funding", "anthropic", "--anthropic-ledger", anthLedger, "--max-usd", "0.5"),
		"relative ledger path":  append(append([]string{"judge", "run"}, base...), "--funding", "anthropic", "--anthropic-ledger", "ledger.jsonl", "--max-usd", "10"),
		"g3 ledger as well":     append(append(append([]string{"judge", "run"}, base...), fund...), "--ledger", w.g3Ledger),
		"unknown funding":       append(append([]string{"judge", "run"}, base...), "--funding", "voyage", "--anthropic-ledger", anthLedger, "--max-usd", "10"),
		"missing key variable":  append(append([]string{"judge", "run"}, base...), fund...),
		"max-usd not a decimal": append(append([]string{"judge", "run"}, base...), "--funding", "anthropic", "--anthropic-ledger", anthLedger, "--max-usd", "1e1"),
	}
	for name, args := range bad {
		out, stderr, err := exec(args...)
		if err == nil || out != "" {
			t.Errorf("%s: accepted (%v)", name, err)
		}
		if strings.Contains(out+stderr+fmt.Sprint(err), fakeKey) {
			t.Errorf("%s: output names the key", name)
		}
	}
	if api.posts.Load() != 0 {
		t.Fatalf("%d requests left before the run was valid", api.posts.Load())
	}
	if _, err := os.Stat(anthLedger); err == nil {
		t.Fatal("a refused run wrote the anthropic ledger")
	}
	if countLines(t, w.g3Ledger, `"kind":"allocation"`) != 1 {
		t.Fatal("a refused run wrote the G3 ledger")
	}

	// a first run is stopped after the 10th request reached the server (a crash, a ^C): that
	// call's outcome is unknown and its hard reserve stays held
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", fakeKey)
	ctx, cancel := context.WithCancel(context.Background())
	api.onPost = func(n int64) {
		if n == 10 {
			cancel()
		}
	}
	var out1, err1 bytes.Buffer
	runErr := runCmd(ctx, append(append([]string{"judge", "run"}, base...), fund...), &out1, &err1)
	if runErr == nil {
		t.Fatal("an interrupted run reported success")
	}
	api.onPost = nil
	n1 := api.posts.Load()
	if n1 < 10 || n1 > 12 {
		t.Fatalf("%d requests before the interruption", n1)
	}
	if countLines(t, w.g3Ledger, `"kind":"allocation"`) != 1 {
		t.Fatalf("the judge allocation went to the G3 ledger")
	}
	if lineCount(anthLedger) != 1 || countLines(t, anthLedger, `"kind":"allocation"`) != 1 || !strings.Contains(readFile(t, anthLedger), `"cap_usd":"10"`) {
		t.Fatalf("anthropic ledger: %s", readFile(t, anthLedger))
	}

	// restart (resume): finished tasks replay, the unknown reserve stays, nothing is sent twice
	out, stderr, err := run("resume")
	var st struct {
		Total, Yes, No, Failed, Unknown, Calls int
		Funding                                string `json:"funding"`
		Exposure                               struct{ SettledPico, UnknownReservePico, OpenReservePico int64 }
	}
	if json.Unmarshal([]byte(out), &st) != nil {
		t.Fatalf("resume: %v %s %q", err, stderr, out)
	}
	if st.Funding != "anthropic" || st.Total != 30 || st.Calls != int(api.posts.Load()) || st.Calls < 29 || st.Calls > 32 {
		t.Fatalf("resume report %+v after %d requests", st, api.posts.Load())
	}
	if st.Exposure.UnknownReservePico < reserve || st.Exposure.OpenReservePico != 0 || st.Exposure.SettledPico <= 0 {
		t.Fatalf("exposure %+v (the interrupted call keeps a hard reserve of %d)", st.Exposure, reserve)
	}
	total := st.Exposure.SettledPico + st.Exposure.UnknownReservePico + st.Exposure.OpenReservePico
	if total > 10*1_000_000_000_000 {
		t.Fatalf("exposure %d exceeds the --max-usd sub-cap", total)
	}
	again := api.posts.Load()
	_, _, _ = run("resume")
	if api.posts.Load() != again {
		t.Fatalf("a second resume sent %d requests", api.posts.Load()-again)
	}
	if api.badKey.Load() != 0 {
		t.Fatalf("%d requests with a wrong path or key", api.badKey.Load())
	}

	// settle closes both allocations, each in its own ledger; the report attributes without double charging
	settle := []string{"report", "--run", w.runDir, "--judge-plan", jplan, "--settle", "--ledger", w.g3Ledger, "--anthropic-ledger", anthLedger}
	out, stderr, err = exec(settle...)
	if err != nil {
		t.Fatalf("settle: %v %s", err, stderr)
	}
	if countLines(t, w.g3Ledger, `"kind":"settlement"`) != 1 || countLines(t, w.g3Ledger, `"kind":"allocation"`) != 1 {
		t.Fatalf("G3 ledger must hold the answer allocation and its settlement only:\n%s", readFile(t, w.g3Ledger))
	}
	if countLines(t, anthLedger, `"kind":"settlement"`) != 1 || countLines(t, anthLedger, `"kind":"allocation"`) != 1 {
		t.Fatalf("anthropic ledger:\n%s", readFile(t, anthLedger))
	}
	var rep parsedReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("report %q: %v", out, err)
	}
	by := rep.Attribution.By
	if by["anthropic"].Settled <= 0 || by["g3-openai"].Settled <= 0 {
		t.Fatalf("attribution by funding: %+v", by)
	}
	a, g := by["anthropic"], by["g3-openai"]
	if rep.Attribution.Total != a.Settled+a.Unknown+a.Open+g.Settled+g.Unknown+g.Open || rep.Attribution.Charged != g.Settled+g.Unknown+g.Open {
		t.Fatalf("total_attributed %d charged_to_g3_budget %d (anthropic %+v g3 %+v): the anthropic stage must be attributed, not charged to the G3 budget",
			rep.Attribution.Total, rep.Attribution.Charged, a, g)
	}
	var sawJudge bool
	for _, s := range rep.Scopes {
		if s.Scope == "g3-cal-judge" {
			sawJudge = s.Funding == "anthropic" && s.State == "closed"
		}
	}
	if !sawJudge {
		t.Fatalf("scopes %+v", rep.Scopes)
	}
	// settling again is idempotent; a wrong anthropic ledger is a funding mismatch and writes nothing
	if _, _, err := exec(settle...); err != nil || lineCount(anthLedger) != 2 {
		t.Fatalf("second settle: %v", err)
	}
	wrong := append(append([]string{}, settle[:len(settle)-1]...), filepath.Join(w.dir, "elsewhere.jsonl"))
	if _, _, err := exec(wrong...); err == nil {
		t.Fatal("settled against another anthropic ledger")
	}
	// after settle nothing is sent again
	posts := api.posts.Load()
	if _, _, err := run("resume"); err == nil || api.posts.Load() != posts {
		t.Fatalf("judge resume after settle: %v", err)
	}

	// the key is never printed, logged or persisted
	if hits := grepTree(t, w.dir, fakeKey); len(hits) != 0 {
		t.Fatalf("the key reached disk: %v", hits)
	}
	for name, s := range map[string]string{"stdout": out1.String(), "stderr": err1.String(), "settle": out + stderr} {
		if strings.Contains(s, fakeKey) {
			t.Fatalf("%s names the key", name)
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func runCmd(ctx context.Context, args []string, out, errb io.Writer) error {
	return run(ctx, args, out, errb)
}

func TestAnthropicJudgeRefusalIsNotAVerdictEndToEnd(t *testing.T) {
	w := newG3World(t)
	api := newFakeMessagesAPI(t)
	api.refuse = func(blind string) bool { return blind[len(blind)-1] < '8' }
	jprof := filepath.Join(w.dir, "haiku-api.json")
	writeFile(t, jprof, map[string]any{"provider": "anthropic", "base_url": api.srv.URL, "model": "claude-haiku-5-5", "reasoning_effort": "medium",
		"schema_mode": "native", "max_output_tokens": 8192, "api_key_env": "MINERVA_ANTHROPIC_API_KEY"})
	jb, _ := os.ReadFile(jprof)
	prof, _ := profileFromSettings(jb)
	entry, err := pricetable.AnthropicEntryJSON(model.RunnerProfileDigest(prof), prof.Model, 128<<10, int64(prof.MaxOutputTokens))
	if err != nil {
		t.Fatal(err)
	}
	ptFile := filepath.Join(w.dir, "price-table.json")
	os.WriteFile(ptFile, []byte(`{"version":"price-table/2","entries":[`+string(entry)+`]}`), 0o600)
	keyFile, o2Out := filepath.Join(w.dir, "blind.key"), filepath.Join(w.dir, "o2-out")
	if _, _, err := exec(append(append([]string{"judge", "export-blind"}, w.suiteArgs...), "--run", w.runDir, "--judge-profile", jprof, "--price-table", ptFile, "--key-file", keyFile, "--create-key", "--out", filepath.Join(w.dir, "blind-out"))...); err != nil {
		t.Fatal(err)
	}
	if _, _, err := exec(append(append([]string{"o2", "export"}, w.suiteArgs...), "--run", w.runDir, "--judge-profile", jprof, "--price-table", ptFile, "--key-file", keyFile,
		"--store", w.rawSrc.Dir, "--space", g3fx.Space, "--n", "6", "--out", o2Out)...); err != nil {
		t.Fatal(err)
	}
	jplan := filepath.Join(o2Out, "private", "JUDGE-PLAN.json")
	anthLedger := filepath.Join(w.dir, "anthropic-budget", "ledger.jsonl")
	os.MkdirAll(filepath.Dir(anthLedger), 0o700)
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", fakeKey)
	args := append(append([]string{"judge", "run"}, w.suiteArgs...), "--run", w.runDir, "--judge-profile", jprof, "--key-file", keyFile, "--price-table", ptFile, "--allow-hosted",
		"--funding", "anthropic", "--anthropic-ledger", anthLedger, "--max-usd", "10")
	out, _, err := exec(args...)
	if err == nil {
		t.Fatal("refusals must leave tasks without a verdict")
	}
	var st struct {
		Yes, No, Failed, Total, Calls int
	}
	if json.Unmarshal([]byte(out), &st) != nil {
		t.Fatal(out)
	}
	if st.Failed == 0 || st.Failed == 30 || st.Yes+st.No+st.Failed != st.Total || int(api.posts.Load()) != st.Calls || st.Calls != 30 {
		t.Fatalf("report %+v after %d requests: a refusal is a failed task, sent once", st, api.posts.Load())
	}
	sOut, _, err := exec("judge", "status", "--run", w.runDir, "--judge-plan", jplan)
	if err != nil || !strings.Contains(sOut, `"failed"`) {
		t.Fatalf("status %q %v", sOut, err)
	}
}

func TestAnthropicJudgeHelpDocumentsFunding(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "never-created")
	for _, args := range [][]string{{"judge", "--help"}, {"judge", "run", "--help"}, {"judge", "resume", "-h"}} {
		out, stderr, err := exec(args...)
		if err != nil || stderr != "" {
			t.Fatalf("%v: %v %q", args, err, stderr)
		}
		for _, w := range []string{"--funding", "anthropic", "--anthropic-ledger", "--max-usd", "--price-table", "MINERVA_ANTHROPIC_API_KEY", "never", "$100"} {
			if !strings.Contains(out, w) {
				t.Errorf("%v: help lacks %q", args, w)
			}
		}
	}
	out, _, _ := exec("report", "--help")
	for _, w := range []string{"--anthropic-ledger", "charged_to_g3_budget", "attribut"} {
		if !strings.Contains(out, w) {
			t.Errorf("report help lacks %q", w)
		}
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("help created files")
	}
}
