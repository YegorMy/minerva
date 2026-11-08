// Package config reads, validates and instantiates reranker settings files. Read, Parse,
// Validate and Hosted do no environment lookup and no network call; New builds an adapter but
// still makes no network call (the first request happens in Rerank).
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

	"aluna/minerva/model"
	"aluna/minerva/rerank"
	"aluna/minerva/rerank/omlx"
)

const (
	ProviderOMLX   = "omlx"
	ProviderVoyage = "voyage"
	// MaxFileBytes bounds a settings file.
	MaxFileBytes = 64 << 10
)

// ErrHosted is wrapped by New when settings target a remote service and Options.AllowHosted is false.
var ErrHosted = errors.New("reranker config targets a remote service")

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Settings is the on-disk reranker profile. It holds public model metadata and an environment
// variable NAME, never a key.
type Settings struct {
	Provider          string `json:"provider"`
	BaseURL           string `json:"base_url"`
	Model             string `json:"model"`
	ModelRevision     string `json:"model_revision"`
	Tokenizer         string `json:"tokenizer"`
	TokenizerRevision string `json:"tokenizer_revision"`
	TokenizerLimit    int    `json:"tokenizer_limit"`
	MaxPairTokens     int    `json:"max_pair_tokens"`
	MaxQueryBytes     int    `json:"max_query_bytes"`
	MaxDocBytes       int    `json:"max_doc_bytes"`
	Framing           string `json:"framing"`
	APIKeyEnv         string `json:"api_key_env"`
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("reranker config: "+format+": %w", append(a, model.ErrInvalid)...)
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

// Parse decodes exactly one JSON object, rejecting unknown fields, null, non-objects, trailing
// values and input over MaxFileBytes, then validates it.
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
	case ProviderOMLX:
		u, ok := parseBaseURL(s.BaseURL)
		if !ok || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return invalid("base_url must be an http(s) URL without credentials, query or fragment")
		}
		if s.Model == "" || s.ModelRevision == "" || s.Tokenizer == "" || s.TokenizerRevision == "" {
			return invalid("model, model_revision, tokenizer and tokenizer_revision are required")
		}
		if s.TokenizerLimit <= 0 || s.MaxPairTokens <= 0 {
			return invalid("tokenizer_limit and max_pair_tokens must be positive")
		}
		if s.MaxPairTokens > s.TokenizerLimit {
			return invalid("max_pair_tokens must not exceed tokenizer_limit")
		}
		if s.MaxQueryBytes < 0 || s.MaxDocBytes < 0 {
			return invalid("max_query_bytes and max_doc_bytes must not be negative")
		}
	case ProviderVoyage:
		return invalid("provider voyage is not implemented yet")
	default:
		return invalid("provider must be omlx")
	}
	return nil
}

// Hosted classifies the endpoint only: it reports whether the settings may send text to a
// non-local service. It is true for an unknown or empty provider and for a base_url that is
// malformed, not http(s), carries userinfo or names a non-loopback host.
func (s Settings) Hosted() bool {
	if s.Provider != ProviderOMLX {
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
func New(s Settings, o Options) (rerank.Reranker, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if s.Hosted() && !o.AllowHosted {
		return nil, fmt.Errorf("%w; pass AllowHosted to send text there", ErrHosted)
	}
	r, err := omlx.New(omlx.Config{
		BaseURL: s.BaseURL, Model: s.Model, ModelRevision: s.ModelRevision,
		Tokenizer: s.Tokenizer, TokenizerRevision: s.TokenizerRevision,
		TokenizerLimit: s.TokenizerLimit, MaxPairTokens: s.MaxPairTokens,
		MaxQueryBytes: s.MaxQueryBytes, MaxDocBytes: s.MaxDocBytes, Framing: s.Framing,
		APIKeyEnv: s.APIKeyEnv, LookupEnv: o.LookupEnv, HTTPClient: o.HTTPClient,
	})
	if err != nil {
		return nil, invalid("adapter rejected the settings or the API key environment variable is unset")
	}
	return r, nil
}
