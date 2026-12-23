package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
	"github.com/YegorMy/minerva/runner/proc"
)

// runnerFlags registers flags shared by execution and help for this command group.
func runnerFlags(name string, f *flag.FlagSet, o *commandOptions) {
	switch name {
	case "runner run", "runner smoke":
		f.StringVar(&o.configPath, "config", "", "runner settings JSON, at most 64 KiB (required)")
		f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit a non-loopback endpoint; sends the request/canary text to a remote service")
		f.StringVar(&o.captureDir, "capture-dir", "", "SYNTHETIC SMOKE ONLY: write raw CLI stdout and redacted meta of each CLI process run into this directory (off by default)")
		if name == "runner run" {
			f.StringVar(&o.requestPath, "request", "", "request JSON file, at most 1 MiB (required)")
			f.DurationVar(&o.timeout, "timeout", 0, "overall deadline, e.g. 90s (0: limits.timeout_ms, else 120s; the smaller one wins)")
		} else {
			f.DurationVar(&o.timeout, "timeout", 0, "deadline per check, e.g. 90s (0: 120s)")
		}
	}
}

const (
	maxRunnerRequestFile = 1 << 20
	maxRunnerTimeoutMS   = 24 * 60 * 60 * 1000
)

// runnerEnv lets tests inject environment lookup and an HTTP client. Production leaves both nil.
var runnerEnv struct {
	LookupEnv  func(string) (string, bool)
	HTTPClient *http.Client
}

// runnerRequestFile is the strict on-disk request for `runner run`.
type runnerRequestFile struct {
	TaskID       string            `json:"task_id"`
	AttemptID    string            `json:"attempt_id"`
	Instructions string            `json:"instructions"`
	Input        string            `json:"input"`
	Schema       json.RawMessage   `json:"schema"`
	Limits       runnerLimitsFile  `json:"limits"`
	Labels       map[string]string `json:"labels"`
}

type runnerLimitsFile struct {
	MaxOutputTokens int `json:"max_output_tokens"`
	TimeoutMS       int `json:"timeout_ms"`
}

func readRunnerRequest(path string) (runnerRequestFile, error) {
	var r runnerRequestFile
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return r, errors.New("runner request must be a readable regular JSON file")
	}
	f, err := os.Open(path)
	if err != nil {
		return r, errors.New("cannot open runner request")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRunnerRequestFile+1))
	if err != nil {
		return r, errors.New("cannot read runner request")
	}
	if len(b) > maxRunnerRequestFile {
		return r, errors.New("runner request exceeds 1 MiB")
	}
	if t := bytes.TrimSpace(b); len(t) == 0 || t[0] != '{' {
		return r, errors.New("runner request must be one JSON object")
	}
	if runner.ValidateStrictJSON(b, 64) != nil {
		return r, errors.New("runner request is not strict JSON (duplicate member, invalid UTF-8 or surrogate, or trailing data)")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return r, errors.New("invalid runner request JSON or unknown field; see runner run --help")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return r, errors.New("unexpected trailing runner request JSON")
	}
	if r.Limits.MaxOutputTokens < 0 || r.Limits.TimeoutMS < 0 || r.Limits.TimeoutMS > maxRunnerTimeoutMS {
		return r, errors.New("runner request limits must be non-negative and timeout_ms at most 24h")
	}
	return r, nil
}

func loadRunner(configPath string, allowHosted bool) (runner.Backend, error) {
	s, err := runnerconfig.Read(configPath)
	if err != nil {
		return nil, err
	}
	b, err := runnerconfig.New(s, runnerconfig.Options{AllowHosted: allowHosted, LookupEnv: runnerEnv.LookupEnv, HTTPClient: runnerEnv.HTTPClient})
	if errors.Is(err, runnerconfig.ErrHosted) {
		return nil, errors.New("runner config targets a remote service and would send request text off this machine; pass --allow-hosted only if you accept that")
	}
	return b, err
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type runnerOutput struct {
	Status        runner.Status      `json:"status"`
	ErrorCode     runner.ErrorCode   `json:"error_code,omitempty"`
	Profile       runner.Profile     `json:"profile"`
	Fingerprint   string             `json:"fingerprint"`
	Usage         runner.Usage       `json:"usage"`
	ActualModel   string             `json:"actual_model"`
	ElapsedMS     int64              `json:"elapsed_ms"`
	Diagnostics   runner.Diagnostics `json:"diagnostics"`
	ContentSHA256 string             `json:"content_sha256,omitempty"`
	Content       json.RawMessage    `json:"content,omitempty"`
}

func resultOutput(b runner.Backend, res runner.Result, elapsed time.Duration) runnerOutput {
	o := runnerOutput{Status: res.Status, ErrorCode: res.ErrorCode, Profile: b.Profile(), Fingerprint: res.Fingerprint, Usage: res.Usage,
		ActualModel: res.Backend.ActualModel, ElapsedMS: elapsed.Milliseconds(), Diagnostics: res.Diagnostics}
	if res.Status == runner.StatusOK {
		o.Content, o.ContentSHA256 = res.Payload, sha256Hex(res.Payload)
	}
	return o
}

func runnerTimeout(flagTimeout time.Duration, ms int) time.Duration {
	t := flagTimeout
	if d := time.Duration(ms) * time.Millisecond; d > 0 && (t <= 0 || d < t) {
		t = d
	}
	if t <= 0 {
		t = runner.DefaultTimeout
	}
	return t
}

func runRunnerRun(ctx context.Context, out io.Writer, o commandOptions) error {
	rf, err := readRunnerRequest(o.requestPath)
	if err != nil {
		return err
	}
	b, err := loadRunner(o.configPath, o.allowHosted)
	if err != nil {
		return err
	}
	schema := []byte(rf.Schema)
	if len(bytes.TrimSpace(schema)) == 0 {
		schema = []byte("{}")
	}
	req := runner.Request{TaskID: rf.TaskID, AttemptID: rf.AttemptID, Instructions: rf.Instructions, Input: rf.Input, Schema: schema,
		Labels: rf.Labels, Limits: runner.Limits{MaxOutputTokens: rf.Limits.MaxOutputTokens}}
	ctx, cancel := context.WithTimeout(ctx, runnerTimeout(o.timeout, rf.Limits.TimeoutMS))
	defer cancel()
	if o.captureDir != "" {
		ctx = proc.WithCapture(ctx, o.captureDir, "run")
	}
	start := time.Now()
	res, runErr := runner.Run(ctx, b, req)
	if runErr != nil {
		// Rejected before any call. The error names the violated rule, never request text.
		return fmt.Errorf("request rejected before any model call (%s): %v", res.ErrorCode, runErr)
	}
	ro := resultOutput(b, res, time.Since(start))
	if err := encode(out, ro); err != nil {
		return err
	}
	if res.Status != runner.StatusOK {
		return fmt.Errorf("runner finished with status %s (%s)", res.Status, res.ErrorCode)
	}
	return nil
}

type smokeCheck struct {
	name         string
	instructions string
	input        string
	schema       string
	verify       func(payload []byte) bool // nil: schema validity alone decides
}

var smokeChecks = []smokeCheck{
	{
		name:         "plain_json",
		instructions: "You return one JSON object and nothing else.",
		input:        `Return the JSON object {"answer":"ok"}.`,
		schema:       `{"type":"object","properties":{"answer":{"type":"string","enum":["ok"]}},"required":["answer"],"additionalProperties":false}`,
	},
	{
		name:         "nested_schema",
		instructions: "You extract a structured record from a short text and return one JSON object.",
		input:        "Text: Alice and Bob visited Paris in spring. Alice carried a camera. Extract the title, the entities with their kind and mention counts, and your confidence.",
		schema: `{"type":"object","properties":{"title":{"type":"string","minLength":1,"maxLength":120},` +
			`"entities":{"type":"array","minItems":1,"maxItems":8,"items":{"type":"object","properties":{"name":{"type":"string","minLength":1},"kind":{"type":"string","enum":["person","place","thing"]},"mentions":{"type":"integer"}},"required":["name","kind","mentions"],"additionalProperties":false}},` +
			`"confidence":{"type":"number"},"complete":{"type":"boolean"}},"required":["title","entities","confidence","complete"],"additionalProperties":false}`,
	},
	{
		name:         "arithmetic",
		instructions: "You answer arithmetic questions and return one JSON object.",
		input:        `Compute 17 + 25 and return {"result": <integer>}.`,
		schema:       `{"type":"object","properties":{"result":{"type":"integer"}},"required":["result"],"additionalProperties":false}`,
		verify: func(p []byte) bool {
			var v struct {
				Result int `json:"result"`
			}
			return json.Unmarshal(p, &v) == nil && v.Result == 42
		},
	},
}

type smokeReport struct {
	Name         string           `json:"name"`
	Status       runner.Status    `json:"status"`
	ErrorCode    runner.ErrorCode `json:"error_code,omitempty"`
	FinishOK     bool             `json:"finish_ok"`
	SchemaValid  *bool            `json:"schema_valid"` // null: the output never reached validation
	AnswerOK     *bool            `json:"answer_ok,omitempty"`
	UsageKnown   map[string]bool  `json:"usage_known"`
	Usage        runner.Usage     `json:"usage"`
	LatencyMS    int64            `json:"latency_ms"`
	ActualModel  string           `json:"actual_model"`
	OK           bool             `json:"ok"`
	HTTPStatus   int              `json:"http_status,omitempty"`
	ErrorSummary string           `json:"detail,omitempty"`
}

func usageKnown(u runner.Usage) map[string]bool {
	return map[string]bool{
		"provider_requests":  u.ProviderRequests != nil,
		"input_tokens":       u.InputTokens != nil,
		"output_tokens":      u.OutputTokens != nil,
		"cache_read_tokens":  u.CacheReadTokens != nil,
		"cache_write_tokens": u.CacheWriteTokens != nil,
		"reasoning_tokens":   u.ReasoningTokens != nil,
	}
}

func runRunnerSmoke(ctx context.Context, out io.Writer, o commandOptions) error {
	b, err := loadRunner(o.configPath, o.allowHosted)
	if err != nil {
		return err
	}
	var reports []smokeReport
	allOK := true
	for i, c := range smokeChecks {
		cctx, cancel := context.WithTimeout(ctx, runnerTimeout(o.timeout, 0))
		if o.captureDir != "" {
			cctx = proc.WithCapture(cctx, o.captureDir, c.name)
		}
		start := time.Now()
		res, runErr := runner.Run(cctx, b, runner.Request{TaskID: "smoke-" + c.name, AttemptID: fmt.Sprintf("smoke-%d", i+1),
			Instructions: c.instructions, Input: c.input, Schema: []byte(c.schema)})
		cancel()
		r := smokeReport{Name: c.name, Status: res.Status, ErrorCode: res.ErrorCode, Usage: res.Usage, UsageKnown: usageKnown(res.Usage),
			LatencyMS: time.Since(start).Milliseconds(), ActualModel: res.Backend.ActualModel, HTTPStatus: res.Diagnostics.HTTPStatus, ErrorSummary: res.Diagnostics.Detail}
		if runErr != nil {
			r.Status, r.ErrorSummary = runner.StatusFailed, "request rejected before any model call"
		}
		// The adapter accepts only finish_reason stop as success, so ok implies a clean finish.
		r.FinishOK = r.Status == runner.StatusOK
		switch {
		case r.Status == runner.StatusOK:
			t := true
			r.SchemaValid = &t
		case r.ErrorCode == runner.CodeSchemaViolation || r.ErrorCode == runner.CodeMalformedJSON || r.ErrorCode == runner.CodeOutputTooLarge:
			f := false
			r.SchemaValid = &f
		}
		r.OK = r.Status == runner.StatusOK
		if r.OK && c.verify != nil {
			ok := c.verify(res.Payload)
			r.AnswerOK, r.OK = &ok, ok
		}
		allOK = allOK && r.OK
		reports = append(reports, r)
	}
	status := "ok"
	if !allOK {
		status = "failed"
	}
	if err := encode(out, map[string]any{"status": status, "profile": b.Profile(), "checks": reports}); err != nil {
		return err
	}
	if !allOK {
		return errors.New("runner smoke: at least one check failed")
	}
	return nil
}
