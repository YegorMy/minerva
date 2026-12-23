// Package common holds the pieces shared by the CLI runner backends: construction checks,
// the profile builder and the mapping of non-parsable process outcomes to Completions.
package common

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/proc"
)

// Config is the part of every CLI backend's settings that is common.
type Config struct {
	Bin           string // absolute path to the pinned CLI
	Model         string
	ModelRevision string
	// AllowHosted must be true: every CLI backend sends data to a hosted provider.
	AllowHosted bool
	// PassEnv names extra environment variables inherited from the parent (for example an
	// API key variable chosen by the owner). Nothing else is inherited besides the base list.
	PassEnv []string
	// SchemaMode is "native" (the CLI enforces the schema; default when empty) or "prompt"
	// (runner.Run appends the schema to the instructions). Backends may reject "native".
	SchemaMode string
	// Timeout is an extra process bound on top of the context; zero means context only.
	Timeout time.Duration
	// MaxStdoutBytes bounds the process output; zero selects proc.DefaultStdoutCap.
	MaxStdoutBytes int
}

// Validate checks the common settings. Errors wrap runner.ErrHosted or runner.ErrUnsupported.
func (c Config) Validate() error {
	if !c.AllowHosted {
		return fmt.Errorf("runner: CLI backends send data to a hosted provider; AllowHosted is required: %w", runner.ErrHosted)
	}
	if !filepath.IsAbs(c.Bin) {
		return fmt.Errorf("runner: CLI binary path must be absolute: %w", runner.ErrUnsupported)
	}
	if strings.TrimSpace(c.Model) == "" || len(c.Model) > 128 || strings.ContainsAny(c.Model, " \t\r\n\x00") {
		return fmt.Errorf("runner: model is empty or malformed: %w", runner.ErrUnsupported)
	}
	if c.SchemaMode != "" && c.SchemaMode != runner.SchemaModeNative && c.SchemaMode != runner.SchemaModePrompt {
		return fmt.Errorf("runner: schema mode must be native or prompt: %w", runner.ErrUnsupported)
	}
	if c.Timeout < 0 {
		return fmt.Errorf("runner: negative timeout: %w", runner.ErrUnsupported)
	}
	if len(c.ModelRevision) > 128 {
		return fmt.Errorf("runner: model revision too long: %w", runner.ErrUnsupported)
	}
	for _, n := range c.PassEnv {
		if !proc.ValidEnvName(n) {
			return fmt.Errorf("runner: invalid environment variable name in PassEnv: %w", runner.ErrUnsupported)
		}
	}
	return nil
}

// PinVersion runs the version probe and maps a mismatch to runner.ErrUnsupported.
func PinVersion(ctx context.Context, c Config, pinned string) error {
	if err := proc.CheckVersion(ctx, c.Bin, pinned, c.PassEnv); err != nil {
		return fmt.Errorf("runner: unsupported CLI version (pinned %s): %s: %w", pinned, err.Error(), runner.ErrUnsupported)
	}
	return nil
}

// Native reports whether the CLI enforces the schema itself (the default).
func (c Config) Native() bool { return c.SchemaMode != runner.SchemaModePrompt }

// Mode returns the profile schema mode.
func (c Config) Mode() string {
	if c.Native() {
		return runner.SchemaModeNative
	}
	return runner.SchemaModePrompt
}

// PinVersionExact is PinVersion for clients whose --version output is matched as a whole.
func PinVersionExact(ctx context.Context, c Config, pinned string, accepted ...string) error {
	if err := proc.CheckVersionExact(ctx, c.Bin, c.PassEnv, accepted...); err != nil {
		return fmt.Errorf("runner: unsupported CLI version (pinned %s): %s: %w", pinned, err.Error(), runner.ErrUnsupported)
	}
	return nil
}

// Identity names a backend's pinned client and isolation profile.
type Identity struct {
	Kind, Short, AdapterName, AdapterRev, Client, Isolation, SchemaMode string
}

// BuildProfile is the single place where the CLI profile is assembled. CLI clients cannot
// control temperature or output token limits, so those are left at their "not set" value.
func BuildProfile(c Config, id Identity) runner.Profile {
	p := runner.Profile{
		Kind:           id.Kind,
		BaseURL:        "cli:" + id.Short,
		Model:          c.Model,
		ModelRevision:  c.ModelRevision,
		JSONSchemaMode: id.SchemaMode,
		AdapterVersion: fmt.Sprintf("%s/%s;client=%s;isolation=%s", id.AdapterName, id.AdapterRev, id.Client, id.Isolation),
	}
	// Temperature stays nil: CLI clients cannot control it. MaxOutputTokens stays 0 for the same reason.
	if id.SchemaMode == runner.SchemaModePrompt {
		p.SchemaFraming = runner.SchemaFramingVersion
	}
	return p
}

func ptr(n int64) *int64 { return &n }

// Ptr returns a pointer to n.
func Ptr(n int64) *int64 { return ptr(n) }

// Fail builds a failed Completion.
func Fail(code runner.ErrorCode, detail string, u runner.Usage) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: code, Usage: u, Diagnostics: runner.Diagnostics{Detail: detail}}
}

// Unsupported is returned by Generate for requests a CLI cannot honour; no process is started.
func Unsupported(detail string) runner.Completion {
	zero := ptr(0)
	return Fail(runner.CodeUnsupported, detail, runner.Usage{ProviderRequests: zero})
}

// CheckLimits rejects limits a CLI cannot enforce (it cannot cap output tokens).
func CheckLimits(req runner.Request) *runner.Completion {
	if req.Limits.MaxOutputTokens != 0 {
		c := Unsupported("CLI backends cannot enforce max_output_tokens")
		return &c
	}
	return nil
}

// Abnormal maps a process outcome that has no parsable result to a Completion. handled is
// false for a clean exit (code 0), which the backend must parse itself.
func Abnormal(r proc.Result) (c runner.Completion, handled bool) {
	switch r.Outcome {
	case proc.NotStarted:
		return Fail(runner.CodeTransport, "process not started: "+r.Reason, runner.Usage{ProviderRequests: ptr(0)}), true
	case proc.Cancelled:
		c := runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled}
		if !r.Started {
			c.Usage.ProviderRequests = ptr(0) // proof that nothing was sent
		}
		return c, true
	case proc.TimedOut:
		// The provider may have processed the request.
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome,
			Diagnostics: runner.Diagnostics{Detail: "deadline exceeded after dispatch"}}, true
	case proc.OutputTooLarge:
		return Fail(runner.CodeOutputTooLarge, "process output exceeded the cap", runner.Usage{}), true
	}
	return runner.Completion{}, false
}

// ExitFailure describes a non-zero exit without echoing stderr.
func ExitFailure(r proc.Result) runner.Completion {
	return Fail(runner.CodeTransport,
		fmt.Sprintf("exit=%d signaled=%v stderr_bytes=%d stderr_sha256=%.16s stderr_class=%s",
			r.ExitCode, r.Signaled, r.Stderr.Bytes, r.Stderr.SHA256, r.Stderr.Class), runner.Usage{})
}

// Spec returns the proc.Spec fields shared by all backends.
func (c Config) Spec(args []string, stdin []byte) proc.Spec {
	return proc.Spec{Bin: c.Bin, Args: args, Stdin: stdin, PassEnv: c.PassEnv, StdoutCap: c.MaxStdoutBytes, Timeout: c.Timeout}
}

// Sum accumulates a token counter over several events. Any unknown contribution (or an
// overflow) makes the whole sum unknown; it never turns into a partial total.
type Sum struct {
	n       int64
	unknown bool
	seen    bool
}

// Add folds one contribution in; nil means unknown.
func (s *Sum) Add(p *int64) {
	s.seen = true
	if p == nil || *p < 0 || s.n > math.MaxInt64-*p {
		s.unknown = true
		return
	}
	s.n += *p
}

// Ptr returns the total, or nil when nothing was added or any contribution was unknown.
func (s Sum) Ptr() *int64 {
	if !s.seen || s.unknown {
		return nil
	}
	n := s.n
	return &n
}

// Total adds the parts of one counter and returns nil if any part is unknown or on overflow.
func Total(parts ...*int64) *int64 {
	var s Sum
	for _, p := range parts {
		s.Add(p)
	}
	return s.Ptr()
}

var uintRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})$`)

// UsageCount decodes a reported non-negative counter; invalid or missing stays unknown.
func UsageCount(raw json.RawMessage) *int64 {
	s := strings.TrimSpace(string(raw))
	if !uintRE.MatchString(s) {
		return nil
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return &n
}
