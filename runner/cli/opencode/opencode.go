// Package opencode is a runner backend that drives "opencode run" in standalone mode. It is
// pinned to one client version and one isolation profile. Only openai/* and anthropic/*
// model ids are accepted. The isolation config and the event stream format are NOT proven by
// unit tests; see runner/cli/README.md for the owner smoke procedure.
package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"aluna/minerva/runner"
	"aluna/minerva/runner/internal/common"
	"aluna/minerva/runner/proc"
)

// Pins.
const (
	ClientVersion    = "2.2.0"
	IsolationProfile = "opencode-2.2.0-denyall/1"
	AdapterName      = "runner-opencode-cli"
	AdapterRevision  = "1"
	Kind             = "opencode-cli"

	// ConfigEnv carries the injected deny-all configuration.
	ConfigEnv = "OPENCODE_CONFIG_CONTENT"
	// DenyAllConfig denies every permission (last matching rule wins) and clears plugins and
	// instructions. It is injected through ConfigEnv, never read from a file.
	DenyAllConfig = `{"$schema":"https://opencode.ai/config.json","update":"disable","permissions":[{"action":"*","resource":"*","effect":"deny"}],"plugins":[],"instructions":[]}`
)

var modelRE = regexp.MustCompile(`^(openai|anthropic)/[A-Za-z0-9][A-Za-z0-9._:-]{0,100}(#[A-Za-z0-9._-]{1,32})?$`)

// Config is the OpenCode CLI backend setting. Model is "openai/<id>" or "anthropic/<id>".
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
	if cfg.SchemaMode == runner.SchemaModeNative {
		return nil, fmt.Errorf("runner: opencode backend has no native schema mode: %w", runner.ErrUnsupported)
	}
	cfg.SchemaMode = runner.SchemaModePrompt
	if !modelRE.MatchString(cfg.Model) {
		return nil, fmt.Errorf("runner: opencode backend accepts only openai/* and anthropic/* model ids: %w", runner.ErrUnsupported)
	}
	if err := common.PinVersionExact(ctx, cfg.Config, ClientVersion, "opencode v"+ClientVersion, ClientVersion); err != nil {
		return nil, err
	}
	return &Backend{cfg: cfg, profile: common.BuildProfile(cfg.Config, common.Identity{
		Kind: Kind, Short: "opencode", AdapterName: AdapterName, AdapterRev: AdapterRevision,
		Client: ClientVersion, Isolation: IsolationProfile, SchemaMode: runner.SchemaModePrompt,
	})}, nil
}

// Profile implements runner.Backend.
func (b *Backend) Profile() runner.Profile { return b.profile }

// Argv returns the exact argument vector. The message is read from stdin; --auto, --continue,
// --session, --server and --file are never used.
func Argv(model string) []string {
	return []string{"run", "--standalone", "--format", "json", "--model", model}
}

// Prompt joins instructions and input (the CLI has no separate system-prompt flag).
func Prompt(instructions, input string) []byte {
	if strings.TrimSpace(instructions) == "" {
		return []byte(input)
	}
	return []byte(instructions + "\n\n---\n\n" + input)
}

type tokens struct {
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	Reasoning json.RawMessage `json:"reasoning"`
	Cache     struct {
		Read  json.RawMessage `json:"read"`
		Write json.RawMessage `json:"write"`
	} `json:"cache"`
}

type part struct {
	Text   string      `json:"text"`
	Reason string      `json:"reason"`
	Tokens *tokens     `json:"tokens"`
	Cost   json.Number `json:"cost"`
}

type event struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Part  *part           `json:"part"`
	Error json.RawMessage `json:"error"`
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

// Generate implements runner.Backend.
func (b *Backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	if c := common.CheckLimits(req); c != nil {
		return *c
	}
	spec := b.cfg.Spec(Argv(b.cfg.Model), Prompt(req.Instructions, req.Input))
	spec.SetEnv = map[string]string{ConfigEnv: DenyAllConfig}
	spec.Backend = "opencode"
	res := proc.Run(ctx, spec)
	if c, handled := common.Abnormal(res); handled {
		return c
	}
	return parse(res)
}

// parse requires exactly one terminal step_finish with reason "stop". length is truncated,
// content-filter a refusal, tool-calls a tool call; a missing or any other terminal marker is
// malformed_response (the process exited 0 but completion is not established). Usage is the
// sum over all step_finish events with unknown propagation.
func parse(res proc.Result) runner.Completion {
	var (
		text                     strings.Builder
		in, out, reason, cr, cw  common.Sum
		cost                     float64
		costOK                   = true
		sawCost, toolSeen, errEv bool
		bad                      bool
		finishes, starts         int
		trailing                 bool
		reasons                  []string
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
		t := strings.ToLower(ev.Type)
		if finishes > 0 && t != "step_finish" && t != "step-finish" {
			trailing = true
		}
		switch {
		case t == "text":
			if ev.Part != nil {
				text.WriteString(ev.Part.Text)
			} else {
				text.WriteString(ev.Text)
			}
		case t == "error" || len(ev.Error) > 0 && string(ev.Error) != "null":
			errEv = true
		case t == "step_finish" || t == "step-finish":
			finishes++
			var tk tokens
			var c json.Number
			rs := ""
			if ev.Part != nil {
				if ev.Part.Tokens != nil {
					tk = *ev.Part.Tokens
				}
				c, rs = ev.Part.Cost, ev.Part.Reason
			}
			reasons = append(reasons, rs)
			in.Add(count(tk.Input))
			out.Add(count(tk.Output))
			reason.Add(count(tk.Reasoning))
			cr.Add(count(tk.Cache.Read))
			cw.Add(count(tk.Cache.Write))
			if cs := c.String(); cs != "" {
				if f, err := strconv.ParseFloat(cs, 64); err == nil && f >= 0 {
					cost, sawCost = cost+f, true
				} else {
					costOK = false
				}
			}
		case t == "step_start" || t == "step-start":
			starts++
		case t == "reasoning":
		default:
			if actionShaped(t) {
				toolSeen = true
			}
		}
	}
	if sc.Err() != nil {
		bad = true
	}
	u := runner.Usage{Cost: runner.Cost{Source: runner.CostUnknown}, OutputTokens: out.Ptr(), ReasoningTokens: reason.Ptr(),
		CacheReadTokens: cr.Ptr(), CacheWriteTokens: cw.Ptr(),
		// InputTokens is the total prompt: fresh plus cache read plus cache write; unknown if any is.
		InputTokens: common.Total(in.Ptr(), cr.Ptr(), cw.Ptr())}
	detail := ""
	if sawCost && costOK {
		if s := strconv.FormatFloat(cost, 'f', -1, 64); costRE.MatchString(s) {
			detail = "cli_reported_usd_equivalent=" + s
		}
	}
	finish := func(code runner.ErrorCode, d string) runner.Completion {
		return common.Fail(code, strings.TrimSpace(d+" "+detail), u)
	}
	switch {
	case toolSeen:
		return finish(runner.CodeToolCall, "opencode reported a tool or permission event")
	case errEv:
		return finish(runner.CodeTransport, "opencode reported an error event")
	case res.ExitCode != 0:
		c := common.ExitFailure(res)
		c.Usage = u
		return c
	case bad:
		return finish(runner.CodeMalformedResponse, "stdout is not a JSON event stream")
	}
	for _, r := range reasons {
		switch r {
		case "stop":
		case "length":
			return finish(runner.CodeTruncated, "step finished with reason length")
		case "content-filter":
			return finish(runner.CodeRefusal, "step finished with reason content-filter")
		case "tool-calls":
			return finish(runner.CodeToolCall, "step finished with reason tool-calls")
		default:
			return finish(runner.CodeMalformedResponse, "step finished without a successful reason")
		}
	}
	switch {
	case starts > 1 || trailing:
		u.InputTokens, u.OutputTokens, u.ReasoningTokens, u.CacheReadTokens, u.CacheWriteTokens = nil, nil, nil, nil, nil
		return finish(runner.CodeMalformedResponse, "events after the terminal step or a second step")
	case finishes != 1:
		return finish(runner.CodeMalformedResponse, "expected exactly one terminal step_finish")
	case strings.TrimSpace(text.String()) == "":
		return finish(runner.CodeMalformedResponse, "no text event")
	}
	return runner.Completion{Status: runner.StatusOK, Content: []byte(strings.TrimSpace(text.String())), Usage: u,
		ServerVersion: ClientVersion, Diagnostics: runner.Diagnostics{Detail: detail}}
}

var actionWords = []string{"command", "file", "patch", "mcp", "web", "tool", "permission", "approval", "exec", "shell"}

func actionShaped(t string) bool {
	for _, w := range actionWords {
		if strings.Contains(t, w) {
			return true
		}
	}
	return false
}
