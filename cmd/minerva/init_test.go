package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	rerankcfg "github.com/YegorMy/minerva/rerank/config"
	"github.com/YegorMy/minerva/source"
)

// The owner the fake launchctl starts is a copy of this test binary running main.
func TestMain(m *testing.M) {
	if os.Getenv("MINERVA_INIT_TEST_OMLX") == "1" {
		serveFakeOMLX(os.Args[1:])
		return
	}
	if os.Getenv("MINERVA_INIT_TEST_CLI") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

const (
	embedID  = "bge-m3-mlx-fp16"
	rerankID = "BAAI-bge-reranker-v2-m3-mlx-fp16"
)

// fakeOMLX serves the oMLX 0.7.2 surface Minerva uses, on loopback.
func fakeOMLX(t *testing.T, ids []string, rerankStatus int) int {
	t.Helper()
	s := httptest.NewServer(omlxHandler(func() []string { return ids }, rerankStatus))
	t.Cleanup(s.Close)
	port, _ := strconv.Atoi(s.URL[strings.LastIndex(s.URL, ":")+1:])
	return port
}

// serveFakeOMLX is the "omlx serve" the fake launchctl starts: it serves the model
// directories that exist in --model-dir and leaves on SIGTERM.
func serveFakeOMLX(args []string) {
	var dir, port string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--model-dir":
			dir = args[i+1]
		case "--port":
			port = args[i+1]
		}
	}
	ids := func() []string {
		var out []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() {
				out = append(out, e.Name())
			}
		}
		return out
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(1)
	}
	srv := &http.Server{Handler: omlxHandler(ids, 200)}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); srv.Shutdown(context.Background()) }()
	srv.Serve(l)
}

func omlxHandler(ids func() []string, rerankStatus int) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/openapi.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"info":{"title":"oMLX API","version":"0.7.2"}}`)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		var data []string
		for _, id := range ids() {
			data = append(data, fmt.Sprintf(`{"id":%q}`, id))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(data, ","))
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad", 400)
			return
		}
		var data []string
		for i, in := range req.Input {
			v := make([]string, 1024)
			for j := range v {
				v[j] = "0"
			}
			v[len(in)%1024] = "1"
			data = append(data, fmt.Sprintf(`{"index":%d,"embedding":[%s]}`, i, strings.Join(v, ",")))
		}
		fmt.Fprintf(w, `{"data":[%s],"model":%q,"usage":{"prompt_tokens":%d,"total_tokens":%d}}`, strings.Join(data, ","), embedID, len(req.Input), len(req.Input))
	})
	mux.HandleFunc("/v1/rerank", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Documents []string }
		if rerankStatus != 200 || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "rerank unavailable", http.StatusInternalServerError)
			return
		}
		var results []map[string]any
		for i := range req.Documents {
			results = append(results, map[string]any{"index": i, "relevance_score": 1.0 / float64(i+1)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": rerankID, "results": results, "usage": map[string]int{"total_tokens": 8 * len(results)}})
	})
	return mux
}

type initEnv struct {
	t          *testing.T
	home, fake string
	hf, omlx   string
}

// newInitEnv gives the run its own HOME and a PATH holding only fake launchctl, claude
// and codex plus the system tools; nothing outside the temp directories is touched.
func newInitEnv(t *testing.T) *initEnv {
	t.Helper()
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("init runs on macOS arm64")
	}
	jq, err := exec.LookPath("jq") // may live only in Homebrew's directory
	if err != nil {
		t.Skip("jq missing")
	}
	e := &initEnv{t: t, home: t.TempDir(), fake: t.TempDir()}
	bin := filepath.Join(e.fake, "bin")
	for _, d := range []string{bin, filepath.Join(e.fake, "loaded"), filepath.Join(e.fake, "clients")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(jq, filepath.Join(bin, "jq")); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{
		"launchctl": `#!/bin/bash
case "$1" in
print) [[ -f "$FAKE/loaded/${2##*/}" ]] ;;
bootstrap) echo "$3" >> "$FAKE/bootstraps"
  /usr/bin/python3 - "$3" "$FAKE" <<'PY'
import os, plistlib, subprocess, sys
plist, fake = sys.argv[1:]
with open(plist, "rb") as f: d = plistlib.load(f)
env = dict(os.environ, MINERVA_INIT_TEST_CLI="1")
log = open(fake + "/job.log", "ab")
p = subprocess.Popen(d["ProgramArguments"], env=env, stdout=log, stderr=log, start_new_session=True)
open(fake + "/loaded/" + d["Label"], "w").write(str(p.pid))
PY
  ;;
esac
`,
		"hf": `#!/bin/bash
echo "$*" >> "$FAKE/hf"
while (($#)); do [[ $1 == --local-dir ]] && mkdir -p "$2"; shift; done
`,
		"omlx": `#!/bin/bash
MINERVA_INIT_TEST_CLI= MINERVA_INIT_TEST_OMLX=1 exec "$TESTBIN" "$@"
`,
	}
	// The fake clients keep the registered command, then its arguments, one per line, and
	// answer "mcp get" in the real formats: Claude prints Command: and Args: lines, Codex
	// prints JSON with --json; a missing entry exits 1 with each client's own text.
	scripts["claude"] = `#!/bin/bash
f="$FAKE/clients/claude"
[[ $1 == mcp ]] || exit 2
case "$2" in
get) if [[ -f $f ]]; then echo "minerva:"; echo "  Scope: User config"; echo "  Command: $(head -1 "$f")"; echo "  Args: $(tail -n +2 "$f" | paste -sd' ' -)"; else echo "No MCP server found with name: minerva" >&2; exit 1; fi ;;
add) shift 2; while [[ $1 != -- ]]; do shift; done; shift; printf '%s\n' "$@" > "$f"; echo add >> "$FAKE/adds" ;;
esac
`
	scripts["codex"] = `#!/bin/bash
f="$FAKE/clients/codex"
[[ $1 == mcp ]] || exit 2
case "$2" in
get) [[ $4 == --json ]] || exit 2
  if [[ -f $f ]]; then tail -n +2 "$f" | jq -Rn --arg c "$(head -1 "$f")" '{name:"minerva",enabled:true,transport:{type:"stdio",command:$c,args:[inputs]}}'; else echo "No MCP server named 'minerva' found." >&2; exit 1; fi ;;
add) shift 2; while [[ $1 != -- ]]; do shift; done; shift; printf '%s\n' "$@" > "$f"; echo add >> "$FAKE/adds" ;;
esac
`
	for name, body := range scripts {
		if name == "hf" || name == "omlx" {
			continue // only the tests that download or start oMLX install these
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	e.hf, e.omlx = scripts["hf"], scripts["omlx"]
	t.Setenv("HOME", e.home)
	t.Setenv("FAKE", e.fake)
	self, _ := os.Executable()
	t.Setenv("TESTBIN", self)
	t.Setenv("PATH", bin+":/usr/bin:/bin:/usr/sbin:/sbin")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "") // --import-history must never see the real history
	t.Setenv("CODEX_HOME", "")
	if got, err := exec.LookPath("jq"); err != nil || filepath.Dir(got) != bin {
		t.Fatal("jq is not reachable from the temporary PATH", got, err)
	}
	// Jobs the fake launchctl started leave through their normal SIGTERM exit (the owner
	// removes its socket), and the test waits until they are gone.
	t.Cleanup(func() {
		jobs, _ := filepath.Glob(filepath.Join(e.fake, "loaded", "*"))
		for _, j := range jobs {
			raw, err := os.ReadFile(j)
			pid, perr := strconv.Atoi(string(raw))
			if err != nil || perr != nil {
				continue
			}
			_ = syscall.Kill(pid, syscall.SIGTERM)
			for i := 0; syscall.Kill(pid, 0) == nil; i++ {
				if i == 200 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Errorf("%s did not stop on SIGTERM", filepath.Base(j))
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	})
	return e
}

func (e *initEnv) read(name string) string {
	raw, _ := os.ReadFile(filepath.Join(e.fake, name))
	return string(raw)
}

func (e *initEnv) init(args ...string) (string, error) {
	var out, errOut bytes.Buffer
	err := execute(append([]string{"init", "--progress", "never"}, args...), &out, &errOut)
	if errOut.Len() != 0 {
		e.t.Fatalf("silent mode wrote %q", errOut.String())
	}
	return out.String(), err
}

func TestInitInstallsRepeatsAndKeepsExistingStore(t *testing.T) {
	e := newInitEnv(t)
	port := strconv.Itoa(fakeOMLX(t, []string{embedID, rerankID}, 200))
	// An existing CLI store with data but no indexes: the reranker_unconfigured case.
	store := filepath.Join(e.home, ".local", "share", "minerva")
	var seed bytes.Buffer
	if err := execute([]string{"--data", store, "import", "--provider", "claude", "--path", "../../testdata/demo", "--origin", "local", "--space", "personal", "--progress", "never"}, &seed, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	out, err := e.init("--port", port)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var res initResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Status != "ready" || res.Data != store || res.Clients["claude"] != "registered" || res.Clients["codex"] != "registered" ||
		!strings.Contains(res.Memory, "checked on your memory") || !strings.Contains(res.Demo, "rerank ok") || !strings.HasPrefix(res.OMLX, "reused") {
		t.Fatalf("%v %s", err, out)
	}
	if got := e.read("clients/claude"); got != filepath.Join(store, "bin", "minerva")+"\n--data\n"+store+"\nmcp\n--stdio\n--space\npersonal\n--agent\nclaude\n" {
		t.Fatal("claude registration:", got)
	}
	pid, bootstraps, adds := e.read("loaded/org.minerva.standalone.owner"), e.read("bootstraps"), e.read("adds")
	if pid == "" || strings.Count(bootstraps, "\n") != 1 || strings.Count(adds, "\n") != 2 {
		t.Fatal("first run", pid, bootstraps, adds)
	}
	// Repeat: nothing is restarted, nothing registered twice, the owner keeps its process.
	out, err = e.init("--port", port)
	if err != nil || !strings.Contains(out, `"claude":"already registered"`) {
		t.Fatalf("%v %s", err, out)
	}
	if e.read("loaded/org.minerva.standalone.owner") != pid || e.read("bootstraps") != bootstraps || e.read("adds") != adds {
		t.Fatal("repeat changed the installation")
	}
	// A registration for the neighbouring store path is reported with an action and never replaced.
	other := filepath.Join(store, "bin", "minerva") + "\n--data\n" + store + "-old\nmcp\n--stdio\n--space\npersonal\n--agent\ncodex\n"
	if err := os.WriteFile(filepath.Join(e.fake, "clients", "codex"), []byte(other), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = e.init("--port", port)
	if err == nil || !strings.Contains(err.Error(), "codex mcp remove minerva") || !strings.Contains(out, `"needs_action"`) || e.read("clients/codex") != other {
		t.Fatalf("%v %s", err, out)
	}
}

func TestInitModelAndRerankFailuresInstallNothing(t *testing.T) {
	e := newInitEnv(t)
	hf := filepath.Join(e.fake, "bin", "hf")
	if err := os.WriteFile(hf, []byte(e.hf), 0700); err != nil {
		t.Fatal(err)
	}
	// A server we do not own lacks the reranker: pinned download, then the exact action.
	port := strconv.Itoa(fakeOMLX(t, []string{embedID}, 200))
	_, err := e.init("--port", port)
	got := e.read("hf")
	if err == nil || !strings.Contains(err.Error(), rerankID) || !strings.Contains(err.Error(), "does not touch a server you run") ||
		!strings.Contains(got, "download flaglow/BAAI-bge-reranker-v2-m3-mlx-fp16 --revision a8ecc6ca754ba536838a57583dc09c63f287b049 --local-dir "+filepath.Join(e.home, ".omlx", "models", rerankID)) || strings.Contains(got, "bge-m3") {
		t.Fatalf("%v %s", err, got)
	}
	// Both models listed but the reranker answers an error: not a success.
	port = strconv.Itoa(fakeOMLX(t, []string{embedID, rerankID}, 500))
	if _, err = e.init("--port", port); err == nil || !strings.Contains(err.Error(), "demo search") || !strings.Contains(err.Error(), "reranker_failed") {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(e.home, "Library"), filepath.Join(e.home, ".local")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s was created", p)
		}
	}
}

func TestInitDryRunAndBadInvocationsHaveNoEffects(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PATH", "")
	var out bytes.Buffer
	if err := execute([]string{"init", "--dry-run"}, &out, new(bytes.Buffer)); err != nil || !strings.Contains(out.String(), "changes nothing") || !strings.Contains(out.String(), "127.0.0.1:8000") || !strings.Contains(out.String(), "0.7.2") {
		t.Fatalf("%v %s", err, out.String())
	}
	for _, args := range [][]string{{"init", "--prefix", "relative"}, {"init", "--label", "bad"}, {"init", "--port", "0"}, {"init", "--space", ""}, {"init", "extra"}, {"init", "--nope"}, {"--data", "rel", "init", "--dry-run"}} {
		if err := execute(args, new(bytes.Buffer), new(bytes.Buffer)); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	// Two candidate stores need an explicit choice; none is created.
	for _, d := range []string{filepath.Join(home, ".local", "share", "minerva"), filepath.Join(home, ".local", "share", "minerva", "store")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "minerva.db"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := execute([]string{"init", "--dry-run", "--prefix", filepath.Join(home, ".local", "share", "minerva")}, new(bytes.Buffer), new(bytes.Buffer)); err == nil || !strings.Contains(err.Error(), "--data") {
		t.Fatal(err)
	}
	for _, d := range []string{"Library", ".omlx"} {
		if _, err := os.Stat(filepath.Join(home, d)); err == nil {
			t.Fatalf("%s created", d)
		}
	}
}

// A machine with no oMLX at all and an empty store: both models are downloaded at their
// pins, oMLX starts as its own LaunchAgent, the owner has no index yet, and both clients
// are registered. The repeat changes nothing.
func TestInitCleanMachineReachesTheClientsAndRepeats(t *testing.T) {
	e := newInitEnv(t)
	for name, body := range map[string]string{"hf": e.hf, "omlx": e.omlx} {
		if err := os.WriteFile(filepath.Join(e.fake, "bin", name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close() // nothing listens on it until the fake LaunchAgent starts oMLX
	out, err := e.init("--port", port)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	prefix := filepath.Join(e.home, ".local", "share", "minerva")
	var res initResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Status != "ready" || res.Data != filepath.Join(prefix, "store") ||
		!strings.HasPrefix(res.OMLX, "started") || res.Owner != "ready" || res.Clients["claude"] != "registered" || res.Clients["codex"] != "registered" ||
		!strings.Contains(res.Demo, "rerank ok") || !strings.Contains(res.Memory, "no search index yet") || strings.Contains(res.Memory, "checked on your memory") {
		t.Fatalf("%v %s", err, out)
	}
	hf := e.read("hf")
	models := filepath.Join(e.home, ".omlx", "models")
	if !strings.Contains(hf, "download mlx-community/bge-m3-mlx-fp16 --revision a37eddded9a6a1273a87fb8b0da0d1cdbd98aeec --local-dir "+filepath.Join(models, embedID)) ||
		!strings.Contains(hf, "download flaglow/BAAI-bge-reranker-v2-m3-mlx-fp16 --revision a8ecc6ca754ba536838a57583dc09c63f287b049 --local-dir "+filepath.Join(models, rerankID)) {
		t.Fatal("downloads:", hf)
	}
	if s, err := rerankcfg.Read(filepath.Join(prefix, "rerank.json")); err != nil || s.CandidatesPerRoute != 20 {
		t.Fatalf("installed rerank.json: %d candidates per route, %v", s.CandidatesPerRoute, err)
	}
	state := func() string {
		return e.read("loaded/org.minerva.standalone.omlx") + e.read("loaded/org.minerva.standalone.owner") + e.read("bootstraps") + e.read("adds") + e.read("hf")
	}
	before := state()
	if strings.Count(e.read("bootstraps"), "\n") != 2 || strings.Count(e.read("adds"), "\n") != 2 {
		t.Fatal("first run:", before)
	}
	out, err = e.init("--port", port)
	if err != nil || !strings.Contains(out, `"claude":"already registered"`) || !strings.Contains(out, `"codex":"already registered"`) || !strings.Contains(out, "launchctl bootout") || state() != before {
		t.Fatalf("repeat changed the installation: %v %s", err, out)
	}
}

// The space of an existing owner job is kept; a different explicit --space is refused.
func TestInitKeepsTheSpaceOfAnExistingOwner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	prefix := filepath.Join(home, ".local", "share", "minerva")
	binary, data := filepath.Join(prefix, "bin", "minerva"), filepath.Join(prefix, "store")
	label := "org.minerva.standalone.owner"
	plist := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	if err := os.MkdirAll(filepath.Dir(plist), 0700); err != nil {
		t.Fatal(err)
	}
	args := []string{binary, "--data", data, "owner", "--time-zone", "UTC", "--space", "work", "--origin", "local", "--claude-root", "/x"}
	if err := os.WriteFile(plist, plistXML(label, "/dev/null", args), 0600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		flags []string
		space string
		err   string
	}{{nil, "work", ""}, {[]string{"--space", "work"}, "work", ""}, {[]string{"--space", "w"}, "", "already runs space work"}} {
		r := &initRun{o: commandOptions{progress: "never", spaceSet: len(c.flags) > 0}, out: new(bytes.Buffer), errOut: new(bytes.Buffer), label: label, port: 8000}
		if len(c.flags) > 0 {
			r.space, r.o.space = c.flags[1], c.flags[1]
		}
		err := r.resolve(data)
		if err == nil {
			err = r.readOwnerJob()
		}
		if c.err == "" && (err != nil || r.space != c.space || !r.polling()) || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Fatalf("%v: %v space %q", c.flags, err, r.space)
		}
	}
}

// claudeHistory puts the synthetic demo session where Claude Code keeps its projects.
func claudeHistory(t *testing.T, home string) string {
	t.Helper()
	root := filepath.Join(home, ".claude", "projects")
	if err := os.CopyFS(root, os.DirFS("../../testdata/demo/projects")); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestInitImportHistoryInstallsAPollingOwner(t *testing.T) {
	e := newInitEnv(t)
	port := strconv.Itoa(fakeOMLX(t, []string{embedID, rerankID}, 200))
	root := claudeHistory(t, e.home)
	out, err := e.init("--port", port, "--import-history")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var res initResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || !maps.Equal(res.History, map[string]string{"claude": root}) {
		t.Fatalf("%v %s", err, out)
	}
	prefix := filepath.Join(e.home, ".local", "share", "minerva")
	plist, err := os.ReadFile(filepath.Join(e.home, "Library", "LaunchAgents", "org.minerva.standalone.owner.plist"))
	if err != nil {
		t.Fatal(err)
	}
	job := &initRun{prefix: prefix, binary: filepath.Join(prefix, "bin", "minerva"), data: res.Data}
	if _, err := job.parseOwnerJob(plist); err != nil || !slices.Equal(job.extra, []string{"--space", "personal", "--origin", "local", "--claude-root", root}) {
		t.Fatalf("%v %q", err, job.extra)
	}
	// The owner's first poll imports the session.
	c, err := connectOwner(t.Context(), res.Data, commandOptions{timeout: 3 * time.Second})
	if err != nil || c == nil {
		t.Fatal("owner is not reachable", err)
	}
	defer c.Close()
	req := readRequest{ID: 1, Method: "source.search", Params: json.RawMessage(`{"space_id":"personal","text":"documented local notes"}`)}
	for i := 0; ; i++ {
		answer := c.read(t.Context(), req)
		if raw, _ := json.Marshal(answer.Result); strings.Contains(string(raw), "documented local notes") {
			break
		}
		if i == 600 {
			t.Fatal("the message was not imported:", answer.Error, e.read("job.log"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	pid, bootstraps := e.read("loaded/org.minerva.standalone.owner"), e.read("bootstraps")
	// The first index may still be publishing; the repeat is made once both routes answer.
	for i := 0; ; i++ {
		answer := c.read(t.Context(), readRequest{ID: 2, Method: "evidence.search", Params: json.RawMessage(`{"space_id":"personal","query":"local project note","max_items":1}`)})
		if raw, _ := json.Marshal(answer.Result); strings.Contains(string(raw), `"status":"matches"`) {
			break
		}
		if i == 600 {
			t.Fatal("the index was not published:", answer.Error, e.read("job.log"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if out, err = e.init("--port", port, "--import-history"); err != nil || e.read("loaded/org.minerva.standalone.owner") != pid || e.read("bootstraps") != bootstraps {
		t.Fatalf("repeat changed the owner: %v %s", err, out)
	}
}

func TestInitImportHistoryLeavesARunningOwner(t *testing.T) {
	e := newInitEnv(t)
	port := strconv.Itoa(fakeOMLX(t, []string{embedID, rerankID}, 200))
	if out, err := e.init("--port", port); err != nil || strings.Contains(out, `"history"`) {
		t.Fatalf("%v %s", err, out)
	}
	claudeHistory(t, e.home)
	plist := filepath.Join(e.home, "Library", "LaunchAgents", "org.minerva.standalone.owner.plist")
	before, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	pid := e.read("loaded/org.minerva.standalone.owner")
	_, err = e.init("--port", port, "--import-history")
	stop := fmt.Sprintf("launchctl bootout gui/%d/org.minerva.standalone.owner", os.Getuid())
	if err == nil || !strings.Contains(err.Error(), stop) || !strings.Contains(err.Error(), "repeat the same init command") {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(plist); !bytes.Equal(before, after) || e.read("loaded/org.minerva.standalone.owner") != pid {
		t.Fatal("the running owner changed")
	}
}

func TestInitImportHistoryWithoutHistoryAndDryRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", "")
	err := execute([]string{"init", "--import-history"}, new(bytes.Buffer), new(bytes.Buffer))
	if err == nil || !strings.Contains(err.Error(), filepath.Join(home, ".claude", "projects")) || !strings.Contains(err.Error(), filepath.Join(home, ".codex", "sessions")) {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatal("created", entries)
	}
	codex := filepath.Join(home, "elsewhere", "sessions")
	t.Setenv("CODEX_HOME", filepath.Dir(codex))
	if err := os.MkdirAll(codex, 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := execute([]string{"init", "--dry-run", "--import-history"}, &out, new(bytes.Buffer)); err != nil || !strings.Contains(out.String(), "codex "+codex) || strings.Contains(out.String(), "claude /") {
		t.Fatalf("%v %s", err, out.String())
	}
	if entries, _ := os.ReadDir(home); len(entries) != 1 {
		t.Fatal("dry run created", entries)
	}
}

func TestInitImportHistoryAddsOnlyWhatAJobLacks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	claudeHistory(t, home)
	codex := filepath.Join(home, ".codex", "sessions")
	if err := os.MkdirAll(codex, 0700); err != nil {
		t.Fatal(err)
	}
	r := &initRun{home: home, space: "work", extra: []string{"--space", "work", "--claude-root", "/x"}}
	if err := r.addHistory(); err != nil || !slices.Equal(r.extra, []string{"--space", "work", "--claude-root", "/x", "--origin", "local", "--codex-root", codex}) ||
		!maps.Equal(r.history, map[string]string{"claude": "/x", "codex": codex}) {
		t.Fatalf("%v %q %v", err, r.extra, r.history)
	}
}

func TestInitImportHistoryFollowsALinkedRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	target := claudeHistory(t, t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, ".claude", "projects")); err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	r := &initRun{home: home, space: "work"}
	if err := r.addHistory(); err != nil || !slices.Equal(r.extra, []string{"--space", "work", "--origin", "local", "--claude-root", target}) || r.history["claude"] != target {
		t.Fatalf("%v %q %v", err, r.extra, r.history)
	}
	if _, _, err := source.SelectSync(t.Context(), r.history["claude"], "claude"); err != nil {
		t.Fatal(err)
	}
}

// A polling owner publishes the lexical index before the vector one.
func TestInitHalfBuiltFirstIndexIsNotAFailureOfAPollingOwner(t *testing.T) {
	var s searchOutput
	if err := json.Unmarshal([]byte(`{"coverage":{"rerank":{"detail":"candidate_route_unavailable"},"routes":[{"name":"lexical","status":"ok"},{"name":"vector","status":"unavailable","detail":"no_generation"}]}}`), &s); err != nil {
		t.Fatal(err)
	}
	if !noIndexYet(s, true) || noIndexYet(s, false) {
		t.Fatal("half built index")
	}
}
