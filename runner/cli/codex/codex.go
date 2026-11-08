// Package codex is a runner backend that drives "codex exec" non-interactively. It is pinned
// to one client version and one isolation profile; any other version is refused at
// construction. Only OpenAI models are accepted. See runner/cli/README.md.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"aluna/minerva/runner"
	"aluna/minerva/runner/internal/common"
	"aluna/minerva/runner/proc"
)

// Pins.
const (
	ClientVersion    = "0.164.0"
	IsolationProfile = "codex-0.164.0-readonly/1"
	AdapterName      = "runner-codex-cli"
	AdapterRevision  = "1"
	Kind             = "codex-cli"

	schemaFile = "output-schema.json"
)

var modelRE = regexp.MustCompile(`^(gpt|o[0-9]|codex|chatgpt)[A-Za-z0-9._-]{0,63}$`)

// Config is the Codex CLI backend setting.
type Config struct{ common.Config }

// Backend implements runner.Backend.
type Backend struct {
	cfg     Config
	profile runner.Profile
}

// New validates cfg (OpenAI models only), requires the pinned client version and returns the
// backend. It runs "<bin> --version" once.
func New(ctx context.Context, cfg Config) (*Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !modelRE.MatchString(cfg.Model) {
		return nil, fmt.Errorf("runner: codex backend accepts only OpenAI model ids (gpt-*, o<N>*, codex-*): %w", runner.ErrUnsupported)
	}
	if err := common.PinVersion(ctx, cfg.Config, ClientVersion); err != nil {
		return nil, err
	}
	return &Backend{cfg: cfg, profile: common.BuildProfile(cfg.Config, common.Identity{
		Kind: Kind, Short: "codex", AdapterName: AdapterName, AdapterRev: AdapterRevision,
		Client: ClientVersion, Isolation: IsolationProfile, SchemaMode: cfg.Mode(),
	})}, nil
}

// Profile implements runner.Backend.
func (b *Backend) Profile() runner.Profile { return b.profile }

// Argv returns the exact argument vector for a working directory that holds the schema file.
// The prompt is read from stdin ("-").
// native adds --output-schema; prompt mode omits it.
func Argv(model, workDir string, native bool) []string {
	a := []string{
		"exec",
		"--ignore-user-config",
		"--ignore-rules",
		"--ephemeral",
		"--skip-git-repo-check",
		"--sandbox", "read-only",
		"--color", "never",
		"--json",
	}
	if native {
		a = append(a, "--output-schema", filepath.Join(workDir, schemaFile))
	}
	return append(a, "--model", model, "-c", `web_search="disabled"`, "-")
}

// Prompt joins instructions and input: "codex exec" has no separate system-prompt flag, so the
// instructions precede the input in the single stdin prompt.
func Prompt(instructions, input string) []byte {
	if strings.TrimSpace(instructions) == "" {
		return []byte(input)
	}
	return []byte(instructions + "\n\n---\n\n" + input)
}

type event struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Item    *struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Usage *struct {
		Input     json.RawMessage `json:"input_tokens"`
		Cached    json.RawMessage `json:"cached_input_tokens"`
		Output    json.RawMessage `json:"output_tokens"`
		Reasoning json.RawMessage `json:"reasoning_output_tokens"`
	} `json:"usage"`
	Error *json.RawMessage `json:"error"`
}

var uintRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})$`)

func count(raw json.RawMessage) *int64 {
	s := strings.TrimSpace(string(raw))
	if !uintRE.MatchString(s) {
		return nil
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return &n
}

func isToolItem(t string) bool {
	switch t {
	case "agent_message", "reasoning", "error", "todo_list", "plan_update":
		return false
	}
	for _, s := range []string{"command", "file_change", "mcp", "web_search", "tool"} {
		if strings.Contains(t, s) {
			return true
		}
	}
	return false
}

// Generate implements runner.Backend.
func (b *Backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	if c := common.CheckLimits(req); c != nil {
		return *c
	}
	spec := b.cfg.Spec(nil, Prompt(req.Instructions, req.Input))
	native := b.cfg.Native()
	if native {
		spec.Files = map[string][]byte{schemaFile: req.Schema}
	}
	spec.ArgsFunc = func(dir string) []string { return Argv(b.cfg.Model, dir, native) }
	res := proc.Run(ctx, spec)
	if c, handled := common.Abnormal(res); handled {
		return c
	}
	return parse(res)
}

func parse(res proc.Result) runner.Completion {
	var (
		last      *string
		usage     = runner.Usage{Cost: runner.Cost{Source: runner.CostUnknown}}
		completed bool
		failedEv  bool
		toolSeen  bool
		bad       bool
	)
	sc := bufio.NewScanner(bytes.NewReader(res.Stdout))
	sc.Buffer(make([]byte, 64<<10), len(res.Stdout)+1)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev event
		if runner.ValidateStrictJSON(line, 32) != nil {
			bad = true
			continue
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			bad = true
			continue
		}
		switch {
		case strings.HasPrefix(ev.Type, "item.") && ev.Item != nil:
			if isToolItem(ev.Item.Type) {
				toolSeen = true
			} else if ev.Item.Type == "agent_message" && ev.Type == "item.completed" {
				t := ev.Item.Text
				last = &t
			}
		case ev.Type == "turn.completed":
			completed = true
			if ev.Usage != nil {
				in, cached := count(ev.Usage.Input), count(ev.Usage.Cached)
				usage.InputTokens, usage.CacheReadTokens = in, cached
				usage.OutputTokens, usage.ReasoningTokens = count(ev.Usage.Output), count(ev.Usage.Reasoning)
			}
		case ev.Type == "turn.failed" || ev.Type == "error":
			failedEv = true
		}
	}
	if sc.Err() != nil {
		bad = true
	}
	switch {
	case toolSeen:
		return common.Fail(runner.CodeToolCall, "codex reported a tool, command, file or web item", usage)
	case failedEv:
		return common.Fail(runner.CodeTransport, "codex reported a failed turn", usage)
	case res.ExitCode != 0:
		c := common.ExitFailure(res)
		c.Usage = usage
		return c
	case bad:
		return common.Fail(runner.CodeMalformedResponse, "stdout is not a codex JSONL event stream", usage)
	case !completed:
		return common.Fail(runner.CodeMalformedResponse, "no turn.completed event", usage)
	case last == nil:
		return common.Fail(runner.CodeMalformedResponse, "no agent message", usage)
	}
	return runner.Completion{Status: runner.StatusOK, Content: []byte(*last), Usage: usage, ServerVersion: ClientVersion}
}
