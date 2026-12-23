package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/YegorMy/minerva"
)

const omlxLabel = "org.minerva.standalone.omlx"

var initLabelRe = regexp.MustCompile(`^org\.minerva\.standalone\.[A-Za-z0-9_-]+$`)

type initModel struct{ id, repo, rev string }

// sourceState is what prepareIndexes learned about the space before the owner started.
type sourceState int

const (
	sourcesNone        sourceState = iota // no store yet, or no source in the space
	sourcesHeldByOwner                    // a running owner holds the store, so it could not be read
	sourcesIndexed                        // sources exist and indexes exist or were just built
)

// initRun is one `minerva init` invocation. Paths are resolved once by resolve.
type initRun struct {
	o                                          commandOptions
	out, errOut                                io.Writer
	home, prefix, data, label, space, modelDir string
	port                                       int
	omlxVersion                                string
	models                                     []initModel // embedding, reranker
	tmp, self, binary, embedPath, rerankPath   string
	extra                                      []string          // arguments of an existing owner job, kept as they are
	history                                    map[string]string // --import-history: client to the root the owner polls
	sources                                    sourceState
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
	History map[string]string `json:"history,omitempty"`
}

func runInit(ctx context.Context, out, errOut io.Writer, dataFlag string, o commandOptions) error {
	r := &initRun{o: o, out: out, errOut: errOut, prefix: o.prefix, label: o.label, space: o.space, modelDir: o.modelDir, port: o.port}
	if err := r.resolve(dataFlag); err != nil {
		return err
	}
	if err := r.readOwnerJob(); err != nil {
		return err
	}
	if o.importHistory {
		if err := r.addHistory(); err != nil {
			return err
		}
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
	res := initResult{Status: "ready", Data: r.data, Prefix: r.prefix, History: r.history}
	r.say("checking oMLX on 127.0.0.1:%d", r.port)
	if res.OMLX, err = r.ensureOMLX(ctx); err != nil {
		return err
	}
	r.say("checking search on a synthetic demo")
	if res.Demo, err = r.smokeDemo(ctx); err != nil {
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
	if r.o.spaceSet && strings.TrimSpace(r.space) == "" {
		return errors.New("--space must not be empty")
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
	if r.models, r.omlxVersion, err = initProfiles(); err != nil {
		return err
	}
	r.embedPath, r.rerankPath = filepath.Join(r.prefix, "embedding.json"), filepath.Join(r.prefix, "rerank.json")
	return nil
}

// addHistory adds the client history found on this Mac to the owner arguments, with the roots
// and order of install.sh. What an existing job already has is left as it is.
func (r *initRun) addHistory() error {
	var checked []string
	found := map[string]string{}
	for _, c := range []struct{ flag, env, dir, sub string }{
		{"--claude-root", "CLAUDE_CONFIG_DIR", ".claude", "projects"},
		{"--codex-root", "CODEX_HOME", ".codex", "sessions"},
	} {
		base := os.Getenv(c.env)
		if base == "" {
			base = filepath.Join(r.home, c.dir)
		}
		root := filepath.Join(base, c.sub)
		checked = append(checked, root)
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			found[c.flag] = root
			// The importer rejects a symlink root, so the real path is passed instead.
			if link, err := os.Lstat(root); err == nil && link.Mode()&fs.ModeSymlink != 0 {
				if found[c.flag], err = filepath.EvalSymlinks(root); err != nil {
					return err
				}
			}
		}
	}
	if len(found) == 0 {
		return fmt.Errorf("--import-history found no history: neither %s nor %s is a directory; repeat without the flag, or set CLAUDE_CONFIG_DIR or CODEX_HOME", checked[0], checked[1])
	}
	add := func(flag, value string) {
		if value != "" && !slices.Contains(r.extra, flag) {
			r.extra = append(r.extra, flag, value)
		}
	}
	add("--space", r.space)
	add("--origin", "local")
	add("--claude-root", found["--claude-root"])
	add("--codex-root", found["--codex-root"])
	r.history = map[string]string{}
	for i := 0; i+1 < len(r.extra); i++ {
		switch r.extra[i] {
		case "--claude-root":
			r.history["claude"] = r.extra[i+1]
		case "--codex-root":
			r.history["codex"] = r.extra[i+1]
		}
	}
	return nil
}

func (r *initRun) printPlan() {
	history := "history is not imported without --import-history"
	if r.history != nil {
		var roots []string
		for _, client := range []string{"claude", "codex"} {
			if root := r.history[client]; root != "" {
				roots = append(roots, client+" "+root)
			}
		}
		history = "imports all earlier and new main sessions of " + strings.Join(roots, ", ")
	}
	fmt.Fprintf(r.out, `Plan (--dry-run changes nothing and makes no network or client calls):
  memory store: %[1]s (kept as is; %[10]s; hooks and agent instructions are not enabled)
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
`, r.data, r.omlxVersion, r.port, r.modelDir, omlxLabel, r.space, r.binary, r.prefix, r.label, history)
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
	err := fs.WalkDir(minerva.InitAssets, ".", func(path string, d fs.DirEntry, err error) error {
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
	patch := func(asset, name string) (string, error) {
		raw, err := minerva.InitAssets.ReadFile(asset)
		if err != nil {
			return "", err
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return "", err
		}
		m["base_url"] = r.base() + "/v1"
		raw, _ = json.MarshalIndent(m, "", "  ")
		path := filepath.Join(r.tmp, name)
		return path, os.WriteFile(path, raw, 0600)
	}
	if r.embedPath, err = patch("testdata/embedding/bge-m3-omlx.example.json", "embedding.json"); err != nil {
		return err
	}
	if r.rerankPath, err = patch("testdata/rerank/bge-reranker-omlx.example.json", "rerank.json"); err != nil {
		return err
	}
	return nil
}

func (r *initRun) base() string { return fmt.Sprintf("http://127.0.0.1:%d", r.port) }

// run executes a command and says which stage failed. Its output is discarded: it can
// hold tokens or paths, and the next action is the same as in install/INSTALL.md.
func (r *initRun) run(ctx context.Context, stage, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s failed (%s, %v); run it by hand as in install/INSTALL.md and read its output", stage, filepath.Base(name), err)
	}
	return nil
}

func (r *initRun) loaded(ctx context.Context, label string) bool {
	return exec.CommandContext(ctx, "launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), label)).Run() == nil
}
