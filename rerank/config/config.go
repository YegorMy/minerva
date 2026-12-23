// Package config reads, validates and instantiates reranker settings files. Read, Parse,
// Validate and Hosted do no environment lookup and no network call; New builds an adapter but
// still makes no network call (the first request happens in Rerank).
package config

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"

	"github.com/YegorMy/minerva/internal/settingsio"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
	"github.com/YegorMy/minerva/rerank/httprerank"
)

const (
	ProviderOMLX   = httprerank.ProviderOMLX
	ProviderHTTP   = httprerank.ProviderHTTP
	ProviderVoyage = "voyage"
	// MaxFileBytes bounds a settings file.
	MaxFileBytes = settingsio.MaxFileBytes
)

// ErrHosted is wrapped by New when settings target a remote service and Options.AllowHosted is false.
var ErrHosted = errors.New("reranker config targets a remote service")

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Settings is the on-disk reranker profile. It holds public model metadata and an environment
// variable NAME, never a key.
type Settings struct {
	Provider           string `json:"provider"`
	BaseURL            string `json:"base_url"`
	Model              string `json:"model"`
	ModelRevision      string `json:"model_revision"`
	Tokenizer          string `json:"tokenizer"`
	TokenizerRevision  string `json:"tokenizer_revision"`
	TokenizerLimit     int    `json:"tokenizer_limit"`
	MaxPairTokens      int    `json:"max_pair_tokens"`
	Framing            string `json:"framing"`
	APIKeyEnv          string `json:"api_key_env"`
	CandidatesPerRoute int    `json:"candidates_per_route,omitempty"` // product search, zero uses the default

}

func invalid(format string, a ...any) error {
	return fmt.Errorf("reranker config: "+format+": %w", append(a, model.ErrInvalid)...)
}

// Read loads a settings file of at most MaxFileBytes and parses it.
func Read(path string) (Settings, error) { return settingsio.Read[Settings](path, invalid) }

// Parse decodes exactly one JSON object, rejecting unknown fields, null, non-objects, trailing
// values and input over MaxFileBytes, then validates it.
func Parse(b []byte) (Settings, error) { return settingsio.Parse[Settings](b, invalid) }

func parseBaseURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, false
	}
	return u, true
}

// Validate checks the settings shape without environment access or network.
func (s Settings) Validate() error {
	if s.CandidatesPerRoute < 0 || s.CandidatesPerRoute > model.MaxSearchPairs/2 {
		return invalid("candidates_per_route must be between 1 and %d when set, or zero for default", model.MaxSearchPairs/2)
	}
	if s.APIKeyEnv != "" && !envName.MatchString(s.APIKeyEnv) {
		return invalid("api_key_env must be an environment variable NAME")
	}
	switch s.Provider {
	case ProviderOMLX, ProviderHTTP:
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
	case ProviderVoyage:
		return invalid("provider voyage is not implemented yet")
	default:
		return invalid("provider must be omlx or http")
	}
	return nil
}

// SearchProfile binds the two adapters to equal dense and lexical candidate budgets.
func (s Settings) SearchProfile(ep model.EmbeddingProfile, rp model.RerankerProfile) model.SearchProfile {
	k := s.CandidatesPerRoute
	if k == 0 {
		k = 50
	}
	return model.SearchProfile{EmbeddingProfileID: model.EmbeddingProfileID(ep), RerankerProfileID: model.RerankerProfileID(rp),
		CandidatePolicy: model.CandidatePolicyRerankV1, DenseTopK: k, LexicalTopK: k, MaxPairs: 2 * k}
}

// Hosted classifies the endpoint only: it reports whether the settings may send text to a
// non-local service. It is true for an unknown or empty provider and for a base_url that is
// malformed, not http(s), carries userinfo or names a non-loopback host.
func (s Settings) Hosted() bool {
	if s.Provider != ProviderOMLX && s.Provider != ProviderHTTP {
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
	r, err := httprerank.New(httprerank.Config{
		Provider: s.Provider, BaseURL: s.BaseURL, Model: s.Model, ModelRevision: s.ModelRevision,
		Tokenizer: s.Tokenizer, TokenizerRevision: s.TokenizerRevision,
		TokenizerLimit: s.TokenizerLimit, MaxPairTokens: s.MaxPairTokens,
		Framing:   s.Framing,
		APIKeyEnv: s.APIKeyEnv, LookupEnv: o.LookupEnv, HTTPClient: o.HTTPClient,
	})
	if err != nil {
		return nil, invalid("adapter rejected the settings or the API key environment variable is unset")
	}
	return r, nil
}
