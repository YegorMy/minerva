// Package config reads, validates and instantiates embedding settings files. Read, Parse,
// Validate and Hosted do no environment lookup and no network call; New builds an adapter
// but still makes no network call (the first request happens in Embed).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"

	"aluna/minerva/embed"
	"aluna/minerva/embed/openaicompat"
	"aluna/minerva/embed/voyage"
	"aluna/minerva/model"
)

const (
	ProviderOpenAICompatible = "openai-compatible"
	ProviderVoyage           = "voyage"
	// MaxFileBytes bounds a settings file.
	MaxFileBytes = 64 << 10
)

// ErrHosted is wrapped by New when settings target a remote service and Options.AllowHosted is false.
var ErrHosted = errors.New("embedding config targets a remote service")

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Settings is the on-disk embedding profile. It holds public model metadata and an
// environment variable NAME, never a key.
type Settings struct {
	Provider         string `json:"provider"`
	BaseURL          string `json:"base_url"`
	Model            string `json:"model"`
	ModelRevision    string `json:"model_revision"`
	Dimensions       int    `json:"dimensions"`
	Normalized       bool   `json:"normalized"`
	Tokenizer        string `json:"tokenizer"`
	MaxTokens        int    `json:"max_tokens"`
	MaxInputRunes    int    `json:"max_input_runes"`
	TruncationTokens int    `json:"truncation_tokens"`
	QueryPrep        string `json:"query_prep"`
	DocumentPrep     string `json:"document_prep"`
	APIKeyEnv        string `json:"api_key_env"`
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("embedding config: "+format+": %w", append(a, model.ErrInvalid)...)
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
	case ProviderVoyage:
		if s.BaseURL != "" || s.ModelRevision != "" || s.Normalized || s.Tokenizer != "" || s.MaxTokens != 0 || s.MaxInputRunes != 0 || s.TruncationTokens != 0 || s.QueryPrep != "" || s.DocumentPrep != "" {
			return invalid("voyage accepts only provider, model, dimensions and api_key_env")
		}
		if s.Model == "" || s.Dimensions <= 0 {
			return invalid("model and positive dimensions are required")
		}
	case ProviderOpenAICompatible:
		u, ok := parseBaseURL(s.BaseURL)
		if !ok || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return invalid("base_url must be an http(s) URL without credentials, query or fragment")
		}
		if s.Model == "" || s.ModelRevision == "" || s.Tokenizer == "" {
			return invalid("model, model_revision and tokenizer are required")
		}
		if s.Dimensions <= 0 || s.MaxTokens <= 0 || s.MaxInputRunes <= 0 {
			return invalid("dimensions, max_tokens and max_input_runes must be positive")
		}
		if s.TruncationTokens < 0 {
			return invalid("truncation_tokens must not be negative")
		}
	default:
		return invalid("provider must be openai-compatible or voyage")
	}
	return nil
}

// Hosted classifies the endpoint only: it reports whether the settings may send text to a
// non-local service. It is true for voyage, an unknown or empty provider, and a base_url that
// is malformed, not http(s), carries userinfo or names a non-loopback host. It does not check
// overall shape validity (for example a missing Model); that is Validate's job, and New runs
// Validate before this guard.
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
// adapter. It makes no HTTP request.
func New(s Settings, o Options) (embed.Embedder, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if s.Hosted() && !o.AllowHosted {
		return nil, fmt.Errorf("%w; pass AllowHosted to send text there", ErrHosted)
	}
	if s.Provider == ProviderVoyage {
		e, err := voyage.New(voyage.Config{Model: s.Model, Dimensions: s.Dimensions, APIKeyEnv: s.APIKeyEnv, LookupEnv: o.LookupEnv, HTTPClient: o.HTTPClient})
		if err != nil {
			return nil, invalid("adapter rejected the settings or the API key environment variable is unset")
		}
		return e, nil
	}
	e, err := openaicompat.New(openaicompat.Config{
		BaseURL: s.BaseURL, Provider: ProviderOpenAICompatible, Model: s.Model, ModelRevision: s.ModelRevision,
		Dimensions: s.Dimensions, Normalized: s.Normalized, Tokenizer: s.Tokenizer, MaxTokens: s.MaxTokens,
		QueryPrep: s.QueryPrep, DocumentPrep: s.DocumentPrep, MaxInputRunes: s.MaxInputRunes,
		TruncationTokens: s.TruncationTokens, APIKeyEnv: s.APIKeyEnv, LookupEnv: o.LookupEnv, HTTPClient: o.HTTPClient,
	})
	if err != nil {
		return nil, invalid("adapter rejected the settings or the API key environment variable is unset")
	}
	return e, nil
}
