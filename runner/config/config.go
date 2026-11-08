// Package config reads, validates and instantiates runner settings files. Read, Parse,
// Validate and Hosted do no environment lookup and no network call; New builds a backend
// but still makes no network call (the first request happens in Generate).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"

	"aluna/minerva/runner"
	"aluna/minerva/runner/openaicompat"
)

const (
	ProviderOpenAICompatible = "openai-compatible"
	// MaxFileBytes bounds a settings file.
	MaxFileBytes = 64 << 10
)

// ErrHosted is wrapped by New when settings target a remote service and Options.AllowHosted is false.
var ErrHosted = runner.ErrHosted

var effortRE = regexp.MustCompile(`^[a-z]{1,16}$`)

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
	switch s.Provider {
	case ProviderOpenAICompatible:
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
		if s.MaxOutputTokens <= 0 || s.MaxOutputTokens > runner.MaxOutputTokensCap {
			return invalid("max_output_tokens must be positive and within the cap")
		}
	case "claude", "codex", "opencode":
		return fmt.Errorf("runner config: CLI provider %q is not implemented yet: %w", s.Provider, runner.ErrUnsupported)
	default:
		return invalid("provider must be openai-compatible")
	}
	return nil
}

// Hosted classifies the endpoint only: it reports whether the settings may send text to a
// non-local service. It is true for an unknown or empty provider and for a base_url that is
// malformed, not http(s), carries userinfo or names a non-loopback host. It does not check
// overall shape validity; New runs Validate before this guard.
func (s Settings) Hosted() bool {
	if s.Provider != ProviderOpenAICompatible {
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
	b, err := openaicompat.New(openaicompat.Config{
		BaseURL: s.BaseURL, Model: s.Model, ModelRevision: s.ModelRevision, Temperature: s.Temperature,
		TokenLimitParam: s.TokenLimitParam, ReasoningEffort: s.ReasoningEffort,
		MaxOutputTokens: s.MaxOutputTokens, SchemaMode: s.SchemaMode,
		APIKeyEnv: s.APIKeyEnv, LookupEnv: o.LookupEnv, HTTPClient: o.HTTPClient,
	})
	if err != nil {
		if errors.Is(err, runner.ErrInvalid) {
			return nil, invalid("adapter rejected the settings or the API key environment variable is unset")
		}
		return nil, err
	}
	return b, nil
}
