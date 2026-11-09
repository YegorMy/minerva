// Package claude is a runner backend that drives the Claude Code CLI in print mode. It is
// pinned to one client version and one isolation profile; any other client version is
// refused at construction. See runner/cli/README.md for what is and is not proven.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"aluna/minerva/runner"
	"aluna/minerva/runner/internal/common"
	"aluna/minerva/runner/proc"
)

// Pins.
const (
	ClientVersion    = "2.1.319"
	IsolationProfile = "claude-2.1.319-safe/1"
	AdapterName      = "runner-claude-cli"
	AdapterRevision  = "1"
	Kind             = "claude-cli"

	// defaultSystem replaces the Claude Code default prompt when the request has none.
	defaultSystem = "You are a careful assistant. Follow the task instructions exactly and return only the requested structured output."
)

// Config is the Claude CLI backend setting.
type Config struct{ common.Config }

// Backend implements runner.Backend.
type Backend struct {
	cfg     Config
	profile runner.Profile
}

// New validates cfg, requires the pinned client version and returns the backend. It runs
// "<bin> --version" once.
func New(ctx context.Context, cfg Config) (*Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := common.PinVersion(ctx, cfg.Config, ClientVersion); err != nil {
		return nil, err
	}
	return &Backend{cfg: cfg, profile: profileOf(cfg)}, nil
}

func profileOf(cfg Config) runner.Profile {
	return common.BuildProfile(cfg.Config, common.Identity{
		Kind: Kind, Short: "claude", AdapterName: AdapterName, AdapterRev: AdapterRevision,
		Client: ClientVersion, Isolation: IsolationProfile, SchemaMode: cfg.Mode(),
	})
}

// ProfileFor returns the profile New would report for cfg, from the pins alone: it validates cfg
// but runs no process, so it needs no client binary and no credentials.
func ProfileFor(cfg Config) (runner.Profile, error) {
	if err := cfg.Validate(); err != nil {
		return runner.Profile{}, err
	}
	return profileOf(cfg), nil
}

// Profile implements runner.Backend.
func (b *Backend) Profile() runner.Profile { return b.profile }

// Argv returns the exact argument vector (without the binary) for a request.
// schema is empty in prompt mode, which omits --json-schema.
func Argv(model, instructions, schema string) []string {
	if strings.TrimSpace(instructions) == "" {
		instructions = defaultSystem
	}
	a := []string{
		"-p",
		"--safe-mode",
		"--output-format", "json",
		"--model", model,
		"--system-prompt", instructions,
		"--tools", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--disable-slash-commands",
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
		"--no-session-persistence",
		"--no-chrome",
	}
	if schema != "" {
		a = append(a, "--json-schema", schema)
	}
	return a
}

type resultObj struct {
	Type           string          `json:"type"`
	Subtype        string          `json:"subtype"`
	IsError        bool            `json:"is_error"`
	StopReason     string          `json:"stop_reason"`
	TerminalReason string          `json:"terminal_reason"`
	NumTurns       json.RawMessage `json:"num_turns"`
	SafetyStops    json.RawMessage `json:"safety_stops"`
	SubagentStats  struct {
		Spawned json.RawMessage `json:"spawned"`
	} `json:"subagent_stats"`
	Result            string                     `json:"result"`
	StructuredOutput  json.RawMessage            `json:"structured_output"`
	TotalCostUSD      json.Number                `json:"total_cost_usd"`
	PermissionDenials []json.RawMessage          `json:"permission_denials"`
	ModelUsage        map[string]json.RawMessage `json:"modelUsage"`
	Usage             struct {
		Input       json.RawMessage `json:"input_tokens"`
		Output      json.RawMessage `json:"output_tokens"`
		CacheRead   json.RawMessage `json:"cache_read_input_tokens"`
		CacheCreate json.RawMessage `json:"cache_creation_input_tokens"`
		Details     struct {
			Thinking json.RawMessage `json:"thinking_tokens"`
		} `json:"output_tokens_details"`
		ServerTool struct {
			WebSearch json.RawMessage `json:"web_search_requests"`
			WebFetch  json.RawMessage `json:"web_fetch_requests"`
		} `json:"server_tool_use"`
	} `json:"usage"`
}

var (
	uintRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})$`)
	costRE = regexp.MustCompile(`^[0-9]{1,6}(\.[0-9]{1,12})?$`)
)

func count(raw json.RawMessage) *int64 {
	s := strings.TrimSpace(string(raw))
	if !uintRE.MatchString(s) {
		return nil
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return &n
}

// usageOf maps the Anthropic usage block. InputTokens counts all prompt tokens (fresh plus
// cache read plus cache creation), so cache read and write tokens are subsets of InputTokens
// and pricing code must never add them on top; it is nil when the base count is missing.
func (r *resultObj) usageOf() runner.Usage {
	u := runner.Usage{Cost: runner.Cost{Source: runner.CostUnknown}}
	in, out := count(r.Usage.Input), count(r.Usage.Output)
	cr, cc := count(r.Usage.CacheRead), count(r.Usage.CacheCreate)
	u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens = out, cr, cc
	u.ReasoningTokens = count(r.Usage.Details.Thinking)
	// The total prompt needs all three buckets; if any is unknown the total is unknown.
	u.InputTokens = common.Total(in, cr, cc)
	return u
}

func (r *resultObj) costDetail() string {
	s := r.TotalCostUSD.String()
	if costRE.MatchString(s) {
		return "cli_reported_usd_equivalent=" + s
	}
	return ""
}

// Generate implements runner.Backend.
func (b *Backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	if c := common.CheckLimits(req); c != nil {
		return *c
	}
	schema := ""
	if b.cfg.Native() {
		schema = string(req.Schema)
	}
	spec := b.cfg.Spec(Argv(b.cfg.Model, req.Instructions, schema), []byte(req.Input))
	spec.Backend, spec.RedactFlags = "claude", []string{"--system-prompt", "--json-schema"}
	res := proc.Run(ctx, spec)
	if c, handled := common.Abnormal(res); handled {
		return c
	}
	return parse(res, b.cfg.Native())
}

type verdict int

const (
	vOK verdict = iota
	vMalformed
	vTool
)

// scan reads the whole supported output form: one result object, or an array of events with
// exactly one result. Passive events (system, and assistant/user messages holding only text or
// thinking blocks) are tolerated; any tool-shaped block or event fails closed.
func scan(stdout []byte) (*resultObj, verdict) {
	if runner.ValidateStrictJSON(bytes.TrimSpace(stdout), 32) != nil {
		return nil, vMalformed
	}
	raw := bytes.TrimSpace(stdout)
	var events []json.RawMessage
	if len(raw) > 0 && raw[0] == '[' {
		if json.Unmarshal(raw, &events) != nil {
			return nil, vMalformed
		}
	} else {
		events = []json.RawMessage{raw}
	}
	var res *resultObj
	for _, e := range events {
		var h struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(e, &h) != nil {
			return nil, vMalformed
		}
		switch h.Type {
		case "result":
			if res != nil {
				return nil, vMalformed
			}
			var r resultObj
			d := json.NewDecoder(bytes.NewReader(e))
			d.UseNumber()
			if d.Decode(&r) != nil {
				return nil, vMalformed
			}
			res = &r
		case "system":
		case "assistant", "user":
			c := bytes.TrimSpace(h.Message.Content)
			if len(c) == 0 || c[0] == '"' || string(c) == "null" {
				continue
			}
			var blocks []struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(c, &blocks) != nil {
				return nil, vMalformed
			}
			for _, bl := range blocks {
				switch bl.Type {
				case "text", "thinking", "redacted_thinking":
				default:
					return nil, vTool
				}
			}
		default:
			if strings.Contains(h.Type, "tool") || strings.Contains(h.Type, "permission") {
				return nil, vTool
			}
			return nil, vMalformed
		}
	}
	if res == nil {
		return nil, vMalformed
	}
	return res, vOK
}

func isZero(raw json.RawMessage) bool {
	n := count(raw)
	return n != nil && *n == 0
}

// cleanStructuredToolUse reports whether a native-schema result that ends with
// stop_reason "tool_use" is exactly the observed pinned form: Claude delivers the schema
// answer through its internal structured-output tool (num_turns 2), with nothing else done.
func (r *resultObj) cleanStructuredToolUse() bool {
	turns := count(r.NumTurns)
	t := bytes.TrimSpace(r.StructuredOutput)
	return len(t) > 0 && t[0] == '{' && len(r.PermissionDenials) == 0 && r.Subtype == "success" &&
		r.TerminalReason == "completed" && !r.IsError && turns != nil && *turns <= 2 &&
		isZero(r.SubagentStats.Spawned) && isZero(r.Usage.ServerTool.WebSearch) &&
		isZero(r.Usage.ServerTool.WebFetch) && isZero(r.SafetyStops)
}

func parse(res proc.Result, native bool) runner.Completion {
	r, v := scan(res.Stdout)
	if v == vTool {
		return common.Fail(runner.CodeToolCall, "claude output contains a tool or permission event", runner.Usage{})
	}
	if v != vOK {
		if res.ExitCode != 0 {
			return common.ExitFailure(res)
		}
		return common.Fail(runner.CodeMalformedResponse, "stdout is not a claude result object", runner.Usage{})
	}
	u := r.usageOf()
	detail := r.costDetail()
	fail := func(code runner.ErrorCode, d string) runner.Completion {
		if detail != "" {
			d += " " + detail
		}
		c := common.Fail(code, d, u)
		return c
	}
	var actual string
	if len(r.ModelUsage) == 1 {
		for k := range r.ModelUsage {
			actual = k
		}
	}
	pos := func(raw json.RawMessage) bool { n := count(raw); return n != nil && *n > 0 }
	switch {
	// Positive evidence of activity or a safety stop is rejected for every mode and stop_reason.
	case pos(r.Usage.ServerTool.WebSearch) || pos(r.Usage.ServerTool.WebFetch) || pos(r.SubagentStats.Spawned):
		c := fail(runner.CodeToolCall, "claude reported server tool or subagent activity")
		c.ActualModel = actual
		return c
	case pos(r.SafetyStops):
		// Safety stops are the model/provider declining to continue, so they map to refusal.
		c := fail(runner.CodeRefusal, "claude reported safety stops")
		c.ActualModel = actual
		return c
	case len(r.PermissionDenials) > 0 || (r.StopReason == "tool_use" && !(native && r.cleanStructuredToolUse())):
		c := fail(runner.CodeToolCall, "tool use or permission request denied")
		c.ActualModel = actual
		return c
	case r.IsError || r.Subtype != "success" || res.ExitCode != 0:
		code := runner.CodeTransport
		switch {
		case r.Subtype == "error_max_turns":
			code = runner.CodeToolCall // a turn loop implies tool/structured retries
		case r.Subtype == "error_max_structured_output_retries":
			code = runner.CodeSchemaViolation
		case r.StopReason == "max_tokens":
			code = runner.CodeTruncated
		case r.StopReason == "refusal":
			code = runner.CodeRefusal
		}
		sub := r.Subtype
		if len(sub) > 48 || !regexp.MustCompile(`^[a-z_]+$`).MatchString(sub) {
			sub = "?"
		}
		c := fail(code, "claude result subtype="+sub)
		c.ActualModel = actual
		return c
	case r.StopReason == "refusal":
		return fail(runner.CodeRefusal, "stop_reason=refusal")
	case r.StopReason == "max_tokens":
		return fail(runner.CodeTruncated, "stop_reason=max_tokens")
	}
	if !native && r.StopReason != "end_turn" {
		return fail(runner.CodeMalformedResponse, "prompt mode requires stop_reason end_turn")
	}
	if native && r.StopReason != "end_turn" && r.StopReason != "tool_use" {
		return fail(runner.CodeMalformedResponse, "unexpected stop_reason")
	}
	content := []byte(r.Result)
	if native {
		content = r.StructuredOutput
		if t := bytes.TrimSpace(content); len(t) == 0 || t[0] != '{' {
			return fail(runner.CodeMalformedResponse, "success without structured_output")
		}
	} else if strings.TrimSpace(r.Result) == "" {
		return fail(runner.CodeMalformedResponse, "success without result text")
	}
	return runner.Completion{
		Status: runner.StatusOK, Content: content, Usage: u, ActualModel: actual,
		ServerVersion: ClientVersion, Diagnostics: runner.Diagnostics{Detail: detail},
	}
}
