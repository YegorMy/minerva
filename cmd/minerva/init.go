package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"aluna/minerva"
	"aluna/minerva/internal/ownersocket"
	"aluna/minerva/model"
)

const omlxLabel = "org.minerva.standalone.omlx"

var initLabelRe = regexp.MustCompile(`^org\.minerva\.standalone\.[A-Za-z0-9_-]+$`)

type initModel struct{ id, repo, rev string }

// initRun is one `minerva init` invocation. Paths are resolved once by resolve.
type initRun struct {
	o                                          commandOptions
	out, errOut                                io.Writer
	home, prefix, data, label, space, modelDir string
	port                                       int
	omlxVersion                                string
	models                                     []initModel // embedding, reranker
	embedProfile, rerankProfile                []byte
	tmp, self, binary, embedPath, rerankPath   string
	extra                                      []string // arguments of an existing owner job, kept as they are
}

type initResult struct {
	Status  string            `json:"status"`
	Data    string            `json:"data"`
	Prefix  string            `json:"prefix"`
	OMLX    string            `json:"omlx"`
	Demo    string            `json:"demo"`
	Owner   string            `json:"owner"`
	Memory  string            `json:"memory"`
	Clients map[string]string `json:"clients"`
}

func runInit(ctx context.Context, out, errOut io.Writer, dataFlag string, o commandOptions) error {
	r := &initRun{o: o, out: out, errOut: errOut, prefix: o.prefix, label: o.label, space: o.space, modelDir: o.modelDir, port: o.port}
	if err := r.resolve(dataFlag); err != nil {
		return err
	}
	if o.dryRun {
		r.printPlan()
		return nil
	}
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return errors.New("init requires macOS on Apple Silicon")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		return errors.New("install jq first (brew install jq); see install/INSTALL.md")
	}
	var err error
	if r.self, err = os.Executable(); err == nil {
		r.self, err = filepath.EvalSymlinks(r.self)
	}
	if err != nil {
		return errors.New("cannot locate this executable")
	}
	if r.tmp, err = os.MkdirTemp("", "minerva-init-"); err != nil {
		return err
	}
	defer os.RemoveAll(r.tmp)
	if err := r.unpack(); err != nil {
		return err
	}
	res := initResult{Status: "ready", Data: r.data, Prefix: r.prefix}
	r.say("checking oMLX on 127.0.0.1:%d", r.port)
	if res.OMLX, err = r.ensureOMLX(ctx); err != nil {
		return err
	}
	r.say("checking search on a synthetic demo")
	if res.Demo, err = r.smokeDemo(ctx); err != nil {
		return err
	}
	if err := r.readOwnerJob(); err != nil {
		return err
	}
	if err := r.prepareIndexes(ctx); err != nil {
		return err
	}
	r.say("installing the owner")
	if err := r.installOwner(ctx); err != nil {
		return err
	}
	res.Owner = "ready"
	r.say("checking the owner and your memory")
	if res.Memory, err = r.verifyOwner(ctx); err != nil {
		return err
	}
	r.say("registering MCP clients")
	var conflict error
	res.Clients, conflict = r.registerClients(ctx)
	if conflict != nil {
		res.Status = "needs_action"
	}
	if err := encode(out, res); err != nil {
		return err
	}
	return conflict
}

func (r *initRun) say(format string, args ...any) {
	if r.o.progress != "never" {
		fmt.Fprintf(r.errOut, "minerva init: "+format+"\n", args...)
	}
}

// resolve validates flags and fixes every path. It reads no network and changes nothing.
func (r *initRun) resolve(dataFlag string) error {
	var err error
	if r.home, err = os.UserHomeDir(); err != nil {
		return errors.New("cannot determine home directory")
	}
	if r.prefix == "" {
		r.prefix = filepath.Join(r.home, ".local", "share", "minerva")
	}
	if r.modelDir == "" {
		r.modelDir = filepath.Join(r.home, ".omlx", "models")
	}
	for _, p := range []string{r.prefix, r.modelDir, dataFlag} {
		if p != "" && !filepath.IsAbs(p) {
			return errors.New("init paths must be absolute")
		}
	}
	if !initLabelRe.MatchString(r.label) || r.label == omlxLabel {
		return errors.New("use a --label in org.minerva.standalone.NAME")
	}
	if r.port < 1 || r.port > 65535 {
		return errors.New("--port must be 1–65535")
	}
	if o := r.o.progress; o != "auto" && o != "never" {
		return errors.New("--progress must be auto or never")
	}
	if r.data = dataFlag; r.data == "" {
		// An existing CLI store is used as it is; a second empty one is never created beside it.
		standalone := filepath.Join(r.prefix, "store")
		cli, err := defaultData()
		if err != nil {
			return err
		}
		hasDB := func(d string) bool { _, err := os.Stat(filepath.Join(d, "minerva.db")); return err == nil }
		switch {
		case cli != standalone && hasDB(cli) && hasDB(standalone):
			return fmt.Errorf("two stores exist (%s and %s); repeat with --data set to the one you want", cli, standalone)
		case cli != standalone && hasDB(cli):
			r.data = cli
		default:
			r.data = standalone
		}
	}
	r.binary = filepath.Join(r.prefix, "bin", "minerva")
	r.embedPath, r.rerankPath = filepath.Join(r.prefix, "embedding.json"), filepath.Join(r.prefix, "rerank.json")
	return nil
}

func (r *initRun) printPlan() {
	fmt.Fprintf(r.out, `Plan (--dry-run changes nothing and makes no network or client calls):
  memory store: %[1]s (kept as is; history is not imported, hooks and agent instructions are not enabled)
  1. oMLX %[2]s on 127.0.0.1:%[3]d: reuse a server that already serves both models. Otherwise download the missing
     software (PyPI, GitHub) and models (Hugging Face, about 1 GB each, into %[4]s) and run oMLX as LaunchAgent %[5]s.
     A server you already run is never touched; if it lacks a model you get the exact action.
  2. Check search with a real query on a throwaway synthetic database (embedding, index, rerank) in a private temp directory.
  3. If an existing store has no search indexes and no polling owner, build them: evidence build --incremental, space %[6]s.
  4. Install the owner with install/install.sh: %[7]s (copy of this binary), embedding.json and rerank.json in %[8]s,
     LaunchAgent %[9]s. Arguments of an existing owner job are kept; a running owner is never stopped or replaced.
  5. Check both profiles on the owner and search your memory without printing results.
  6. Register MCP server "minerva" for installed Claude Code (--scope user) and Codex; differing entries are left alone.
Privacy: models run on this Mac and all queries stay on 127.0.0.1. The only downloads are software and model files.
`, r.data, r.omlxVersionOrPinned(), r.port, r.modelDir, omlxLabel, r.space, r.binary, r.prefix, r.label)
}

func (r *initRun) omlxVersionOrPinned() string {
	if _, v, err := initProfiles(); err == nil {
		return v
	}
	return "0.7.2"
}

// initProfiles reads the pinned models and oMLX version from the shipped profiles.
func initProfiles() ([]initModel, string, error) {
	var models []initModel
	version := ""
	for _, path := range []string{"testdata/embedding/bge-m3-omlx.example.json", "testdata/rerank/bge-reranker-omlx.example.json"} {
		raw, err := minerva.InitAssets.ReadFile(path)
		if err != nil {
			return nil, "", err
		}
		var q struct {
			Model         string `json:"model"`
			ModelRevision string `json:"model_revision"`
		}
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, "", err
		}
		m := initModel{id: q.Model}
		for _, part := range strings.Split(q.ModelRevision, ";") {
			if hf, ok := strings.CutPrefix(part, "hf:"); ok {
				m.repo, m.rev, _ = strings.Cut(hf, "@")
			}
			if v, ok := strings.CutPrefix(part, "omlx:"); ok {
				version = v
			}
		}
		if m.id == "" || m.repo == "" || m.rev == "" || version == "" {
			return nil, "", errors.New("shipped model profile is incomplete")
		}
		models = append(models, m)
	}
	return models, version, nil
}

// unpack writes the shipped installer, profiles and demo to a private temp tree and
// prepares profiles whose base_url points at this run's oMLX port.
func (r *initRun) unpack() error {
	var err error
	if r.models, r.omlxVersion, err = initProfiles(); err != nil {
		return err
	}
	err = fs.WalkDir(minerva.InitAssets, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(r.tmp, path)
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		raw, err := minerva.InitAssets.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0700)
	})
	if err != nil {
		return err
	}
	patch := func(asset, name string) (string, []byte, error) {
		raw, err := minerva.InitAssets.ReadFile(asset)
		if err != nil {
			return "", nil, err
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return "", nil, err
		}
		m["base_url"] = r.base() + "/v1"
		raw, _ = json.MarshalIndent(m, "", "  ")
		path := filepath.Join(r.tmp, name)
		return path, raw, os.WriteFile(path, raw, 0600)
	}
	if r.embedPath, r.embedProfile, err = patch("testdata/embedding/bge-m3-omlx.example.json", "embedding.json"); err != nil {
		return err
	}
	if r.rerankPath, r.rerankProfile, err = patch("testdata/rerank/bge-reranker-omlx.example.json", "rerank.json"); err != nil {
		return err
	}
	return nil
}

func (r *initRun) base() string { return fmt.Sprintf("http://127.0.0.1:%d", r.port) }

// run executes a command, streaming its progress to stderr unless silent. Errors carry
// only a short tail of its output.
func (r *initRun) run(ctx context.Context, name string, args ...string) (string, error) {
	var buf bytes.Buffer
	var w io.Writer = &buf
	if r.o.progress != "never" {
		w = io.MultiWriter(&buf, r.errOut)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &buf, w
	err := cmd.Run()
	tail := strings.TrimSpace(buf.String())
	if len(tail) > 400 {
		tail = tail[len(tail)-400:]
	}
	if err != nil {
		return tail, fmt.Errorf("%s failed: %s", filepath.Base(name), tail)
	}
	return tail, nil
}

func (r *initRun) loaded(ctx context.Context, label string) bool {
	return exec.CommandContext(ctx, "launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), label)).Run() == nil
}

// --- oMLX ---

// probe reports whether a server answers on the port and which pinned models it does not serve.
func (r *initRun) probe(ctx context.Context) (bool, []initModel, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}
	get := func(path string, v any) error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.base()+path, nil)
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return errors.New("unexpected status")
		}
		return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(v)
	}
	var api struct {
		Info struct{ Title, Version string }
	}
	if err := get("/openapi.json", &api); err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return false, r.models, nil
		}
		return false, nil, fmt.Errorf("127.0.0.1:%d answers but is not oMLX %s; stop that program or pass another --port", r.port, r.omlxVersion)
	}
	if api.Info.Title != "oMLX API" || api.Info.Version != r.omlxVersion {
		return false, nil, fmt.Errorf("127.0.0.1:%d serves %s %s, not oMLX %s; use another --port for the pinned version (see install/INSTALL.md)", r.port, api.Info.Title, api.Info.Version, r.omlxVersion)
	}
	var list struct{ Data []struct{ ID string } }
	if err := get("/v1/models", &list); err != nil {
		return false, nil, fmt.Errorf("oMLX on port %d does not list its models", r.port)
	}
	var missing []initModel
	for _, m := range r.models {
		found := false
		for _, d := range list.Data {
			found = found || d.ID == m.id
		}
		if !found {
			missing = append(missing, m)
		}
	}
	return true, missing, nil
}

func (r *initRun) ensureOMLX(ctx context.Context) (string, error) {
	up, missing, err := r.probe(ctx)
	if err != nil {
		return "", err
	}
	if up && len(missing) == 0 {
		return "reused: already serving both models", nil
	}
	hf, omlx, err := r.tools(ctx, len(missing) > 0, !up)
	if err != nil {
		return "", err
	}
	for _, m := range missing {
		r.say("downloading %s (resumes an incomplete directory)", m.id)
		if _, err := r.run(ctx, hf, "download", m.repo, "--revision", m.rev, "--local-dir", filepath.Join(r.modelDir, m.id)); err != nil {
			return "", err
		}
	}
	if up {
		_, missing, err = r.probe(ctx)
		if err != nil {
			return "", err
		}
		if len(missing) > 0 {
			action := "add " + r.modelDir + " to that server's model directories and restart it, then repeat this command"
			if _, err := os.Stat(r.agentPlist(omlxLabel)); err == nil {
				action = fmt.Sprintf("run launchctl kickstart -k gui/%d/%s so it rescans %s, then repeat this command", os.Getuid(), omlxLabel, r.modelDir)
			}
			return "", fmt.Errorf("the oMLX on port %d does not serve %s; this command does not touch a server you run: %s", r.port, missing[0].id, action)
		}
		return "reused: models downloaded and served", nil
	}
	if err := r.startOMLX(ctx, omlx); err != nil {
		return "", err
	}
	return "started: LaunchAgent " + omlxLabel, nil
}

// tools finds hf and omlx in PATH or the minerva-tools environment and creates that
// environment (python3.12 venv, as in INSTALL.md) when a needed one is missing.
func (r *initRun) tools(ctx context.Context, needHF, needOMLX bool) (hf, omlx string, err error) {
	venv := filepath.Join(r.home, ".local", "share", "minerva-tools", "venv")
	find := func(name string) string {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		p := filepath.Join(venv, "bin", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
		return ""
	}
	hf, omlx = find("hf"), find("omlx")
	if (needHF && hf == "") || (needOMLX && omlx == "") {
		py, err := exec.LookPath("python3.12")
		if err != nil {
			return "", "", errors.New("hf/omlx not found and python3.12 is missing; run brew install python@3.12 or install them as in install/INSTALL.md")
		}
		r.say("creating the Python environment %s", venv)
		if _, err := r.run(ctx, py, "-m", "venv", venv); err != nil {
			return "", "", err
		}
		spec := "omlx @ git+https://github.com/jundot/omlx.git@v" + r.omlxVersion
		if _, err := r.run(ctx, filepath.Join(venv, "bin", "python"), "-m", "pip", "install", spec, "huggingface_hub"); err != nil {
			return "", "", err
		}
		hf, omlx = find("hf"), find("omlx")
	}
	if (needHF && hf == "") || (needOMLX && omlx == "") {
		return "", "", errors.New("hf or omlx is still missing after installation; see install/INSTALL.md")
	}
	return hf, omlx, nil
}

func (r *initRun) agentPlist(label string) string {
	return filepath.Join(r.home, "Library", "LaunchAgents", label+".plist")
}

// startOMLX runs a local oMLX as its own user LaunchAgent. A differing job is never replaced.
func (r *initRun) startOMLX(ctx context.Context, omlx string) error {
	args := []string{omlx, "serve", "--model-dir", r.modelDir, "--host", "127.0.0.1", "--port", fmt.Sprint(r.port)}
	want := plistXML(omlxLabel, filepath.Join(r.prefix, "omlx.log"), args)
	path := r.agentPlist(omlxLabel)
	switch have, err := os.ReadFile(path); {
	case err == nil && !bytes.Equal(have, want):
		return fmt.Errorf("LaunchAgent %s exists with other settings; run launchctl bootout gui/%d/%s, remove %s and repeat this command", omlxLabel, os.Getuid(), omlxLabel, path)
	case err != nil && !os.IsNotExist(err):
		return err
	case err != nil:
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := os.MkdirAll(r.prefix, 0700); err != nil {
			return err
		}
		if err := os.WriteFile(path, want, 0600); err != nil {
			return err
		}
	}
	if !r.loaded(ctx, omlxLabel) {
		if _, err := r.run(ctx, "launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), path); err != nil {
			return err
		}
	}
	for i := 0; i < 90; i++ {
		if up, missing, err := r.probe(ctx); err == nil && up {
			if len(missing) > 0 {
				return fmt.Errorf("local oMLX does not serve %s; inspect %s", missing[0].id, filepath.Join(r.prefix, "omlx.log"))
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("oMLX did not become ready; inspect %s", filepath.Join(r.prefix, "omlx.log"))
}

func plistXML(label, log string, args []string) []byte {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<plist version=\"1.0\"><dict>\n")
	fmt.Fprintf(&b, "<key>Label</key><string>%s</string>\n<key>ProgramArguments</key><array>", esc(label))
	for _, a := range args {
		fmt.Fprintf(&b, "<string>%s</string>", esc(a))
	}
	fmt.Fprintf(&b, "</array>\n<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>\n<key>StandardErrorPath</key><string>%[1]s</string><key>StandardOutPath</key><string>%[1]s</string>\n</dict></plist>\n", esc(log))
	return b.Bytes()
}

// --- retrieval checks ---

func (r *initRun) cli(args ...string) (string, error) {
	var out bytes.Buffer
	err := execute(args, &out, io.Discard)
	return out.String(), err
}

// smokeDemo runs the real rerank-v1 path on a one-off database made from the synthetic demo.
func (r *initRun) smokeDemo(ctx context.Context) (string, error) {
	db := filepath.Join(r.tmp, "demo-store")
	steps := [][]string{
		{"import", "--provider", "claude", "--path", filepath.Join(r.tmp, "testdata", "demo"), "--origin", "init-demo", "--space", "demo", "--progress", "never"},
		{"evidence", "build", "--space", "demo", "--embedding-config", r.embedPath, "--progress", "never"},
	}
	for _, s := range steps {
		if _, err := r.cli(append([]string{"--data", db}, s...)...); err != nil {
			return "", fmt.Errorf("demo %s failed: %v", s[0], err)
		}
	}
	raw, err := r.cli("--data", db, "evidence", "search", "--space", "demo", "--query", "local project note", "--embedding-config", r.embedPath, "--rerank-config", r.rerankPath, "--max-items", "3")
	if err != nil {
		return "", fmt.Errorf("demo search failed: %v", err)
	}
	if err := searchOK(raw); err != nil {
		return "", fmt.Errorf("demo search: %v; check the two models on port %d (see install/INSTALL.md)", err, r.port)
	}
	return "rerank ok on a throwaway synthetic database", nil
}

// searchOK accepts only matches with a working reranker; it reports codes, never text.
func searchOK(raw string) error {
	var res searchOutput
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return errors.New("unreadable result")
	}
	if res.Coverage.Rerank == nil {
		return fmt.Errorf("status=%s without reranker coverage", res.Status)
	}
	if res.Status != "matches" || len(res.Hits) == 0 || res.Coverage.Rerank.Status != "ok" {
		return fmt.Errorf("status=%s rerank=%s %s", res.Status, res.Coverage.Rerank.Status, res.Coverage.Rerank.Detail)
	}
	return nil
}

// --- owner ---

// readOwnerJob loads the arguments of an existing job of this label, so reinstalling keeps them.
func (r *initRun) readOwnerJob() error {
	raw, err := os.ReadFile(r.agentPlist(r.label))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var args []string
	d := xml.NewDecoder(bytes.NewReader(raw))
	for inArgs := false; ; {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "string" && inArgs {
				var s string
				_ = d.DecodeElement(&s, &t)
				args = append(args, s)
			}
			if t.Name.Local == "key" {
				var k string
				_ = d.DecodeElement(&k, &t)
				inArgs = k == "ProgramArguments"
			}
		case xml.EndElement:
			if t.Name.Local == "array" {
				inArgs = false
			}
		}
	}
	if len(args) < 4 || args[0] != r.binary || args[1] != "--data" || args[2] != r.data || args[3] != "owner" {
		return fmt.Errorf("%s already runs another store or binary; choose another --label, or boot it out and remove %s", r.label, r.agentPlist(r.label))
	}
	for i := 4; i < len(args); i++ {
		switch args[i] {
		case "--time-zone":
			i++ // follows the Mac's zone, as the installer sets it
		case "--embedding-config", "--rerank-config":
			// The installer sets both; a job pointing elsewhere is not overwritten.
			own := filepath.Join(r.prefix, map[string]string{"--embedding-config": "embedding.json", "--rerank-config": "rerank.json"}[args[i]])
			if i++; i >= len(args) || args[i] != own {
				return fmt.Errorf("%s uses its own %s; remove that argument from the job or choose another --label", r.label, args[i-1])
			}
		default:
			r.extra = append(r.extra, args[i])
		}
	}
	return nil
}

func (r *initRun) polling() bool {
	for _, a := range r.extra {
		if a == "--claude-root" || a == "--codex-root" || a == "--aluna-root" {
			return true
		}
	}
	return false
}

// prepareIndexes publishes missing indexes of an existing, idle store with the standard
// incremental build. A live owner or a polling job owns that work.
func (r *initRun) prepareIndexes(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(r.data, "minerva.db")); err != nil || r.polling() {
		return nil
	}
	if path, err := ownersocket.Locate(r.data); err != nil || path != "" {
		return err
	}
	svc, err := minerva.OpenReadOnly(ctx, r.data)
	if err != nil {
		return errors.New("cannot open the existing store to prepare indexes; close the program that holds it and repeat")
	}
	auth := model.Auth{Principal: "local-owner", Owner: true}
	has, err := svc.HasEvidenceSources(ctx, auth, r.space)
	stale := false
	for _, kind := range []model.GenerationKind{model.GenerationLexical, model.GenerationVector} {
		if _, aerr := svc.ActiveEvidenceGeneration(ctx, auth, r.space, kind); errors.Is(aerr, model.ErrNotFound) {
			stale = true
		}
	}
	svc.Close()
	if err != nil || !has || !stale {
		return err
	}
	r.say("building search indexes for space %s (embeddings run locally)", r.space)
	if _, err := r.cli("--data", r.data, "evidence", "build", "--space", r.space, "--incremental", "--embedding-config", r.embedPath, "--progress", "never"); err != nil {
		return fmt.Errorf("index build failed: %v", err)
	}
	return nil
}

func (r *initRun) installOwner(ctx context.Context) error {
	args := []string{"--prefix", r.prefix, "--data", r.data, "--label", r.label, "--port", fmt.Sprint(r.port), "--binary", r.self}
	for _, a := range r.extra {
		args = append(args, "--owner-arg", a)
	}
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/bash", append([]string{filepath.Join(r.tmp, "install", "install.sh")}, args...)...)
	cmd.Stdout, cmd.Stderr = io.Discard, &buf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(buf.String()), "minerva install:"))
		return fmt.Errorf("owner install failed: %s. Nothing of your data was changed; if this names your own service, boot it out as shown and repeat the command", msg)
	}
	return nil
}

// verifyOwner connects with both explicit profiles (the owner compares their hashes) and
// searches the memory without printing any result.
func (r *initRun) verifyOwner(ctx context.Context) (string, error) {
	o := commandOptions{embeddingConfig: filepath.Join(r.prefix, "embedding.json"), rerankConfig: filepath.Join(r.prefix, "rerank.json"), timeout: time.Minute}
	client, err := connectOwner(ctx, r.data, o)
	if err != nil {
		return "", fmt.Errorf("the running owner does not use these profiles (%v); boot out %s and repeat, or choose another --data", err, r.label)
	}
	if client == nil {
		return "", errors.New("the owner is not reachable on its socket; inspect " + filepath.Join(r.prefix, "owner.log"))
	}
	defer client.Close()
	params, _ := json.Marshal(evidenceSearchParams{SearchEvidenceRequest: model.SearchEvidenceRequest{SpaceID: r.space, Query: "memory", MaxItems: 1}})
	res := client.read(ctx, readRequest{ID: 1, Method: "evidence.search", Params: params})
	if res.Error != "" {
		return "", errors.New("owner search failed: " + res.Error)
	}
	raw, _ := json.Marshal(res.Result)
	var s searchOutput
	if json.Unmarshal(raw, &s) != nil {
		return "", errors.New("owner search returned an unreadable result")
	}
	switch {
	case s.Coverage.Rerank != nil && s.Coverage.Rerank.Status == "ok":
		return "checked on your memory: search answered with a working reranker", nil
	case s.Coverage.Rerank != nil && s.Coverage.Rerank.Detail != "":
		return "", fmt.Errorf("search on your memory is not working: status=%s rerank=%s %s", s.Status, s.Coverage.Rerank.Status, s.Coverage.Rerank.Detail)
	}
	return fmt.Sprintf("not checked on your memory (status=%s: empty, or indexes not published yet); the demo check passed. Repeat after importing history", s.Status), nil
}

// --- clients ---

// registerClients adds the stdio server to each installed client unless an identical
// registration exists. A differing or unreadable registration is reported, never replaced.
func (r *initRun) registerClients(ctx context.Context) (map[string]string, error) {
	status := map[string]string{}
	var problems []string
	for _, c := range []string{"claude", "codex"} {
		bin, err := exec.LookPath(c)
		if err != nil {
			status[c] = "skipped: not installed; repeat init after installing it"
			continue
		}
		server := []string{r.binary, "--data", r.data, "mcp", "--stdio", "--space", r.space, "--agent", c}
		add := []string{"mcp", "add", "minerva", "--"}
		if c == "claude" {
			add = []string{"mcp", "add", "--scope", "user", "--transport", "stdio", "minerva", "--"}
		}
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		var got bytes.Buffer
		get := exec.CommandContext(cctx, bin, "mcp", "get", "minerva")
		get.Stdout, get.Stderr = &got, &got
		getErr := get.Run()
		cancel()
		text := got.String()
		var exit *exec.ExitError
		switch {
		case getErr == nil:
			if strings.Contains(text, r.binary) && strings.Contains(text, r.data) && strings.Contains(text, "--space "+r.space) && strings.Contains(text, "--agent "+c) {
				status[c] = "already registered"
			} else {
				status[c] = "conflict: a different minerva entry exists"
				problems = append(problems, fmt.Sprintf("%s mcp remove minerva (add --scope user for Claude), then repeat", c))
			}
		case errors.As(getErr, &exit) && strings.Contains(strings.ToLower(text), "no mcp server"):
			cctx, cancel := context.WithTimeout(ctx, time.Minute)
			err := exec.CommandContext(cctx, bin, append(add, server...)...).Run()
			cancel()
			if err != nil {
				status[c] = "failed: registration command failed"
				problems = append(problems, c+" registration failed; run it yourself as in install/INSTALL.md")
			} else {
				status[c] = "registered"
			}
		default:
			status[c] = "not changed: could not check the existing registration"
			problems = append(problems, c+" mcp get failed; fix the client and repeat")
		}
	}
	if len(problems) > 0 {
		return status, errors.New("client registration needs action: " + strings.Join(problems, "; "))
	}
	return status, nil
}
