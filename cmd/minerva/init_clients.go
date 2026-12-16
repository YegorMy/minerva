package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"
)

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
		args := []string{"--data", r.data, "mcp", "--stdio", "--space", r.space, "--agent", c}
		add := []string{"mcp", "add", "minerva", "--"}
		get := []string{"mcp", "get", "minerva"}
		if c == "claude" {
			add = []string{"mcp", "add", "--scope", "user", "--transport", "stdio", "minerva", "--"}
		} else {
			get = append(get, "--json")
		}
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		out, getErr := exec.CommandContext(cctx, bin, get...).Output()
		cancel()
		var exit *exec.ExitError
		switch {
		case getErr == nil:
			if registeredAs(c, string(out), r.binary, args) {
				status[c] = "already registered"
			} else {
				status[c] = "conflict: a different minerva entry exists"
				problems = append(problems, fmt.Sprintf("%s mcp remove minerva (add --scope user for Claude), then repeat", c))
			}
		case errors.As(getErr, &exit) && noSuchServer(c, string(out)+string(exit.Stderr)):
			cctx, cancel := context.WithTimeout(ctx, time.Minute)
			err := exec.CommandContext(cctx, bin, append(append(add, r.binary), args...)...).Run()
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

func noSuchServer(client, text string) bool {
	if client == "codex" {
		return strings.Contains(text, "No MCP server named 'minerva' found.")
	}
	return strings.Contains(text, "No MCP server found with name: minerva")
}

// registeredAs compares the exact command and arguments. Codex answers with JSON (only
// the transport is read, so env values are never looked at); Claude prints "Command:" and
// "Args:" lines.
func registeredAs(client, out, command string, args []string) bool {
	if client == "codex" {
		var e struct {
			Enabled   bool `json:"enabled"`
			Transport struct {
				Type    string   `json:"type"`
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"transport"`
		}
		t := &e.Transport
		return json.Unmarshal([]byte(out), &e) == nil && e.Enabled && t.Type == "stdio" && t.Command == command && slices.Equal(t.Args, args)
	}
	var gotCommand, gotArgs string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Command: "); ok {
			gotCommand = v
		}
		if v, ok := strings.CutPrefix(line, "Args: "); ok {
			gotArgs = v
		}
	}
	return gotCommand == command && gotArgs == strings.Join(args, " ")
}
