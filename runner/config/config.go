// Package config reads, validates and instantiates runner settings files. Read, Parse,
// Validate and Hosted do no environment lookup and no network call; New builds a backend
// but still makes no network call (the first request happens in Generate).
package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"aluna/minerva/runner"
	"aluna/minerva/runner/anthropic"
	"aluna/minerva/runner/cli/claude"
	"aluna/minerva/runner/cli/codex"
	"aluna/minerva/runner/cli/opencode"
	"aluna/minerva/runner/internal/common"
	"aluna/minerva/runner/openaicompat"
)

const (
	ProviderOpenAICompatible = "openai-compatible"
	ProviderOpenAIBatch      = "openai-batch"
	ProviderAnthropic        = "anthropic"
	ProviderClaudeCLI        = "claude-cli"
	ProviderCodexCLI         = "codex-cli"
	ProviderOpenCodeCLI      = "opencode-cli"
	// MaxFileBytes bounds a settings file.
	MaxFileBytes = 64 << 10
)

// ErrHosted is wrapped by New when settings target a remote service and Options.AllowHosted is false.
var ErrHosted = runner.ErrHosted

var effortRE = regexp.MustCompile(`^[a-z]{1,16}$`)

var apiVersionRE = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Settings is the on-disk runner profile. It holds public model metadata and an environment
// variable NAME, never a key.
type Settings struct {
	Provider        string   `json:"provider"`
	BaseURL         string   `json:"base_url"`
	Model           string   `json:"model"`
	ModelRevision   string   `json:"model_revision"`
	Temperature     *float64 `json:"temperature"` // optional: null/absent omits the parameter
	MaxOutputTokens int      `json:"max_output_tokens"`
	SchemaMode      string   `json:"schema_mode"`
	TokenLimitParam string   `json:"token_limit_param"` // max_tokens (default) or max_completion_tokens
	ReasoningEffort string   `json:"reasoning_effort"`  // optional, sent verbatim
	APIKeyEnv       string   `json:"api_key_env"`
	APIVersion      string   `json:"api_version"` // anthropic only; "" selects the adapter default
	// CLI providers only: absolute path of the pinned client and an optional process timeout
	// such as "90s" (1s..30m) on top of the call deadline.
	BinaryPath string `json:"binary_path"`
	Timeout    string `json:"timeout"`
}

func isCLI(p string) bool {
	return p == ProviderClaudeCLI || p == ProviderCodexCLI || p == ProviderOpenCodeCLI
}

func (s Settings) cliTimeout() (time.Duration, bool) {
	if s.Timeout == "" {
		return 0, true
	}
	d, err := time.ParseDuration(s.Timeout)
	return d, err == nil && d >= time.Second && d <= 30*time.Minute
}

func (s Settings) validateCLI() error {
	if s.BaseURL != "" || s.APIKeyEnv != "" || s.Temperature != nil || s.TokenLimitParam != "" || s.ReasoningEffort != "" {
		return invalid("base_url, api_key_env, temperature, token_limit_param and reasoning_effort do not apply to CLI providers")
	}
	if s.MaxOutputTokens != 0 {
		return invalid("max_output_tokens cannot be enforced by CLI providers and must be 0 or absent")
	}
	if !filepath.IsAbs(s.BinaryPath) || len(s.BinaryPath) > 1024 {
		return invalid("binary_path must be an absolute path")
	}
	if s.Model == "" || s.ModelRevision == "" {
		return invalid("model and model_revision are required")
	}
	if _, ok := s.cliTimeout(); !ok {
		return invalid("timeout must be a duration between 1s and 30m")
	}
	switch s.SchemaMode {
	case "", runner.SchemaModeNative:
		if s.Provider == ProviderOpenCodeCLI {
			return invalid("opencode-cli supports schema_mode prompt only")
		}
	case runner.SchemaModePrompt:
	default:
		return invalid("schema_mode must be native or prompt for CLI providers")
	}
	return nil
}

// validateAnthropic is pure: no environment, no network.
func (s Settings) validateAnthropic() error {
	if s.BaseURL != "" {
		u, ok := parseBaseURL(s.BaseURL)
		if !ok || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return invalid("base_url must be an http(s) URL without credentials, query or fragment")
		}
	}
	if s.APIKeyEnv == "" {
		return invalid("api_key_env is required for anthropic")
	}
	if s.Temperature != nil || s.TokenLimitParam != "" || s.BinaryPath != "" {
		return invalid("temperature, token_limit_param and binary_path do not apply to anthropic")
	}
	if s.Model == "" {
		return invalid("model is required")
	}
	if s.SchemaMode != "" && s.SchemaMode != runner.SchemaModeNative {
		return invalid("anthropic supports schema_mode native only")
	}
	switch s.ReasoningEffort {
	case "low", "medium", "high", "max":
	default:
		return invalid("reasoning_effort must be low, medium, high or max for anthropic")
	}
	if s.MaxOutputTokens <= 0 || s.MaxOutputTokens > runner.MaxOutputTokensCap {
		return invalid("max_output_tokens must be positive and within the cap")
	}
	if s.APIVersion != "" && !apiVersionRE.MatchString(s.APIVersion) {
		return invalid("api_version must look like 2026-10-21")
	}
	if _, ok := s.cliTimeout(); !ok {
		return invalid("timeout must be a duration between 1s and 30m")
	}
	return nil
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("runner config: "+format+": %w", append(a, runner.ErrInvalid)...)
}

// Read loads a settings file of at most MaxFileBytes and parses it.
func Read(path string) (Settings, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return Settings{}, invalid("must be a readable regular JSON file")
	}
	f, err := os.Open(path)
	if err != nil {
		return Settings{}, invalid("cannot open file")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return Settings{}, invalid("cannot read file")
	}
	return Parse(b)
}

// Parse decodes exactly one JSON object, rejecting unknown fields, null, non-objects,
// trailing values and input over MaxFileBytes, then validates it.
func Parse(b []byte) (Settings, error) {
	var s Settings
	if len(b) > MaxFileBytes {
		return s, invalid("exceeds 64 KiB")
	}
	if t := bytes.TrimSpace(b); len(t) == 0 || t[0] != '{' {
		return s, invalid("must be one JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return Settings{}, invalid("invalid JSON object or unknown field")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return Settings{}, invalid("unexpected trailing JSON")
	}
	if err := s.Validate(); err != nil {
		return Settings{}, err
	}
	return s, nil
}

func parseBaseURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, false
	}
	return u, true
}

// Validate checks the settings shape without environment access or network.
func (s Settings) Validate() error {
	if s.APIKeyEnv != "" && !envName.MatchString(s.APIKeyEnv) {
		return invalid("api_key_env must be an environment variable NAME")
	}
	if s.APIVersion != "" && s.Provider != ProviderAnthropic {
		return invalid("api_version applies to the anthropic provider only")
	}
	switch s.Provider {
	case ProviderAnthropic:
		return s.validateAnthropic()
	case ProviderOpenAICompatible, ProviderOpenAIBatch:
		u, ok := parseBaseURL(s.BaseURL)
		if !ok || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return invalid("base_url must be an http(s) URL without credentials, query or fragment")
		}
		if s.Model == "" || s.ModelRevision == "" {
			return invalid("model and model_revision are required")
		}
		if s.Temperature != nil && (math.IsNaN(*s.Temperature) || *s.Temperature < 0 || *s.Temperature > 2) {
			return invalid("temperature must be within 0..2 when set")
		}
		if s.TokenLimitParam != "" && s.TokenLimitParam != openaicompat.TokenLimitMaxTokens && s.TokenLimitParam != openaicompat.TokenLimitMaxCompletionTokens {
			return invalid("token_limit_param must be max_tokens or max_completion_tokens")
		}
		if s.ReasoningEffort != "" && !effortRE.MatchString(s.ReasoningEffort) {
			return invalid("reasoning_effort must match ^[a-z]{1,16}$")
		}
		if s.SchemaMode != runner.SchemaModeNone && s.SchemaMode != runner.SchemaModePrompt && s.SchemaMode != runner.SchemaModeNative {
			return invalid("schema_mode must be none, prompt or native")
		}
		if s.Provider == ProviderOpenAIBatch && s.SchemaMode != runner.SchemaModeNative {
			return invalid("openai-batch requires schema_mode native")
		}
		if s.MaxOutputTokens <= 0 || s.MaxOutputTokens > runner.MaxOutputTokensCap {
			return invalid("max_output_tokens must be positive and within the cap")
		}
	case ProviderClaudeCLI, ProviderCodexCLI, ProviderOpenCodeCLI:
		return s.validateCLI()
	default:
		return invalid("provider must be openai-compatible, openai-batch, anthropic, claude-cli, codex-cli or opencode-cli")
	}
	return nil
}

// Hosted classifies the endpoint only: it reports whether the settings may send text to a
// non-local service. It is true for an unknown or empty provider and for a base_url that is
// malformed, not http(s), carries userinfo or names a non-loopback host. It does not check
// overall shape validity; New runs Validate before this guard.
func (s Settings) Hosted() bool {
	if s.Provider != ProviderOpenAICompatible && s.Provider != ProviderOpenAIBatch {
		return true
	}
	u, ok := parseBaseURL(s.BaseURL)
	if !ok || u.User != nil {
		return true
	}
	host := u.Hostname()
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// Options tune New.
type Options struct {
	AllowHosted bool
	LookupEnv   func(string) (string, bool) // default os.LookupEnv
	HTTPClient  *http.Client
}

// New validates s, enforces the hosted guard before any environment lookup, then builds the
// backend. It makes no HTTP request.
func New(s Settings, o Options) (runner.Backend, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if s.Hosted() && !o.AllowHosted {
		return nil, fmt.Errorf("%w; pass AllowHosted to send text there", ErrHosted)
	}
	if isCLI(s.Provider) {
		return newCLI(s)
	}
	if s.Provider == ProviderAnthropic {
		return newAnthropic(s, o)
	}
	cfg := openaicompat.Config{
		BaseURL: s.BaseURL, Model: s.Model, ModelRevision: s.ModelRevision, Temperature: s.Temperature,
		TokenLimitParam: s.TokenLimitParam, ReasoningEffort: s.ReasoningEffort,
		MaxOutputTokens: s.MaxOutputTokens, SchemaMode: s.SchemaMode,
		APIKeyEnv: s.APIKeyEnv, LookupEnv: o.LookupEnv, HTTPClient: o.HTTPClient,
	}
	var b runner.Backend
	var err error
	if s.Provider == ProviderOpenAIBatch {
		b, err = openaicompat.NewBatch(cfg)
	} else {
		b, err = openaicompat.New(cfg)
	}
	if err != nil {
		if errors.Is(err, runner.ErrInvalid) {
			return nil, invalid("adapter rejected the settings or the API key environment variable is unset")
		}
		return nil, err
	}
	return b, nil
}

// newAnthropic reads the key from the variable the settings name (the only environment access)
// and builds the native Anthropic backend. It sends nothing. The hosted guard has already passed.
func newAnthropic(s Settings, o Options) (runner.Backend, error) {
	lookup := o.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	key, ok := lookup(s.APIKeyEnv)
	if key = strings.TrimSpace(key); !ok || key == "" {
		return nil, invalid("the API key environment variable is unset or empty")
	}
	base := strings.TrimRight(s.BaseURL, "/")
	if base == "" {
		base = anthropic.DefaultBaseURL
	}
	ver := s.APIVersion
	if ver == "" {
		ver = anthropic.DefaultAPIVersion
	}
	timeout, _ := s.cliTimeout()
	b, err := anthropic.New(anthropic.Options{
		Profile: runner.Profile{
			Kind: anthropic.Kind, BaseURL: base, Model: s.Model, ModelRevision: s.ModelRevision,
			MaxOutputTokens: s.MaxOutputTokens, JSONSchemaMode: runner.SchemaModeNative,
			ReasoningEffort: s.ReasoningEffort, AdapterVersion: anthropic.AdapterVersion,
			APIVersion: ver, Thinking: anthropic.ThinkingAdaptiveOmitted,
		},
		APIKey: key, HTTPClient: o.HTTPClient, ClientTimeout: timeout,
	})
	if err != nil {
		if errors.Is(err, runner.ErrInvalid) || errors.Is(err, runner.ErrUnsupported) {
			return nil, invalid("adapter rejected the settings")
		}
		return nil, err
	}
	return b, nil
}

// newCLI builds a CLI backend. It runs the pinned "--version" probe (one short process) but
// sends no text. The hosted guard has already passed.
func newCLI(s Settings) (runner.Backend, error) {
	cc := cliConfig(s)
	ctx := context.Background()
	switch s.Provider {
	case ProviderClaudeCLI:
		return claude.New(ctx, claude.Config{Config: cc})
	case ProviderCodexCLI:
		return codex.New(ctx, codex.Config{Config: cc})
	default:
		return opencode.New(ctx, opencode.Config{Config: cc})
	}
}

func cliConfig(s Settings) common.Config {
	timeout, _ := s.cliTimeout()
	return common.Config{Bin: s.BinaryPath, Model: s.Model, ModelRevision: s.ModelRevision,
		AllowHosted: true, SchemaMode: s.SchemaMode, Timeout: timeout}
}

// ClaudeCLIProfile is the profile New reports for claude-cli settings, derived from the settings
// and the adapter pins alone. It starts no process and needs no client binary or credentials.
func ClaudeCLIProfile(s Settings) (runner.Profile, error) {
	if err := s.Validate(); err != nil {
		return runner.Profile{}, err
	}
	if s.Provider != ProviderClaudeCLI {
		return runner.Profile{}, fmt.Errorf("config: settings provider %q is not %s", s.Provider, ProviderClaudeCLI)
	}
	return claude.ProfileFor(claude.Config{Config: cliConfig(s)})
}
