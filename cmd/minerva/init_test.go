package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The owner the fake launchctl starts is a copy of this test binary running main.
func TestMain(m *testing.M) {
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
	mux := http.NewServeMux()
	mux.HandleFunc("/openapi.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"info":{"title":"oMLX API","version":"0.7.2"}}`)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		var data []string
		for _, id := range ids {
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
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	port, _ := strconv.Atoi(s.URL[strings.LastIndex(s.URL, ":")+1:])
	return port
}

type initEnv struct {
	t          *testing.T
	home, fake string
	hf         string
}

// newInitEnv gives the run its own HOME and a PATH holding only fake launchctl, claude
// and codex plus the system tools; nothing outside the temp directories is touched.
func newInitEnv(t *testing.T) *initEnv {
	t.Helper()
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("init runs on macOS arm64")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq missing")
	}
	e := &initEnv{t: t, home: t.TempDir(), fake: t.TempDir()}
	bin := filepath.Join(e.fake, "bin")
	for _, d := range []string{bin, filepath.Join(e.fake, "loaded"), filepath.Join(e.fake, "clients")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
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
`,
	}
	for _, c := range []string{"claude", "codex"} {
		scripts[c] = `#!/bin/bash
f="$FAKE/clients/$(basename "$0")"
[[ $1 == mcp ]] || exit 2
case "$2" in
get) if [[ -f $f ]]; then echo "minerva:"; echo "  Command: $(cat "$f")"; else echo "No MCP server found with name: minerva" >&2; exit 1; fi ;;
add) shift 2; while [[ $1 != -- ]]; do shift; done; shift; echo "$*" > "$f"; echo add >> "$FAKE/adds" ;;
esac
`
	}
	for name, body := range scripts {
		if name == "hf" {
			continue // only the model test installs a fake hf
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	e.hf = scripts["hf"]
	t.Setenv("HOME", e.home)
	t.Setenv("FAKE", e.fake)
	t.Setenv("PATH", bin+":/usr/bin:/bin:/usr/sbin:/sbin")
	t.Setenv("XDG_DATA_HOME", "")
	t.Cleanup(func() {
		jobs, _ := filepath.Glob(filepath.Join(e.fake, "loaded", "*"))
		for _, j := range jobs {
			if raw, err := os.ReadFile(j); err == nil {
				if pid, err := strconv.Atoi(string(raw)); err == nil {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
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
	if got := e.read("clients/claude"); !strings.Contains(got, filepath.Join(store, "bin", "minerva")+" --data "+store+" mcp --stdio --space personal --agent claude") {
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
	// A different registration is reported with an action and never replaced.
	if err := os.WriteFile(filepath.Join(e.fake, "clients", "codex"), []byte("/other mcp"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = e.init("--port", port)
	if err == nil || !strings.Contains(err.Error(), "codex mcp remove minerva") || !strings.Contains(out, `"needs_action"`) || e.read("clients/codex") != "/other mcp\n" && e.read("clients/codex") != "/other mcp" {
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
	for _, args := range [][]string{{"init", "--prefix", "relative"}, {"init", "--label", "bad"}, {"init", "--port", "0"}, {"init", "extra"}, {"init", "--nope"}, {"--data", "rel", "init", "--dry-run"}} {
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
