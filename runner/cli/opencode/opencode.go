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

func count(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(string(raw))
	if !uintRE.MatchString(s) {
		return 0, false
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n, true
}

type acc struct {
	n          int64
	known, bad bool
}

func (a *acc) add(raw json.RawMessage) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	if n, ok := count(raw); ok {
		a.n, a.known = a.n+n, true
	} else {
		a.bad = true
	}
}
func (a acc) ptr() *int64 {
	if !a.known || a.bad {
		return nil
	}
	n := a.n
	return &n
}

// Generate implements runner.Backend.
func (b *Backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	if c := common.CheckLimits(req); c != nil {
		return *c
	}
	spec := b.cfg.Spec(Argv(b.cfg.Model), Prompt(req.Instructions, req.Input))
	spec.SetEnv = map[string]string{ConfigEnv: DenyAllConfig}
	res := proc.Run(ctx, spec)
	if c, handled := common.Abnormal(res); handled {
		return c
	}
	return parse(res)
}

func parse(res proc.Result) runner.Completion {
	var (
		text                     strings.Builder
		in, out, reason, cr, cw  acc
		cost                     float64
		costOK                   = true
		sawCost, toolSeen, errEv bool
		bad                      bool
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
		switch {
		case t == "text":
			if ev.Part != nil {
				text.WriteString(ev.Part.Text)
			} else {
				text.WriteString(ev.Text)
			}
		case t == "error" || len(ev.Error) > 0 && string(ev.Error) != "null":
			errEv = true
		case strings.Contains(t, "tool") || strings.Contains(t, "permission"):
			toolSeen = true
		case t == "step_finish" || t == "step-finish":
			if ev.Part == nil {
				continue
			}
			if tk := ev.Part.Tokens; tk != nil {
				in.add(tk.Input)
				out.add(tk.Output)
				reason.add(tk.Reasoning)
				cr.add(tk.Cache.Read)
				cw.add(tk.Cache.Write)
			}
			if c := ev.Part.Cost.String(); c != "" {
				if f, err := strconv.ParseFloat(c, 64); err == nil && f >= 0 {
					cost, sawCost = cost+f, true
				} else {
					costOK = false
				}
			}
		}
	}
	if sc.Err() != nil {
		bad = true
	}
	u := runner.Usage{Cost: runner.Cost{Source: runner.CostUnknown}, OutputTokens: out.ptr(), ReasoningTokens: reason.ptr(), CacheReadTokens: cr.ptr(), CacheWriteTokens: cw.ptr()}
	if p := in.ptr(); p != nil {
		total := *p
		for _, a := range []acc{cr, cw} {
			if q := a.ptr(); q != nil {
				total += *q
			}
		}
		u.InputTokens = &total
	}
	detail := ""
	if sawCost && costOK {
		if s := strconv.FormatFloat(cost, 'f', -1, 64); costRE.MatchString(s) {
			detail = "cli_reported_usd_equivalent=" + s
		}
	}
	switch {
	case toolSeen:
		return common.Fail(runner.CodeToolCall, "opencode reported a tool or permission event "+detail, u)
	case errEv:
		return common.Fail(runner.CodeTransport, "opencode reported an error event "+detail, u)
	case res.ExitCode != 0:
		c := common.ExitFailure(res)
		c.Usage = u
		return c
	case bad:
		return common.Fail(runner.CodeMalformedResponse, "stdout is not a JSON event stream", u)
	case strings.TrimSpace(text.String()) == "":
		return common.Fail(runner.CodeMalformedResponse, "no text event", u)
	}
	return runner.Completion{Status: runner.StatusOK, Content: []byte(strings.TrimSpace(text.String())), Usage: u,
		ServerVersion: ClientVersion, Diagnostics: runner.Diagnostics{Detail: strings.TrimSpace(detail)}}
}
