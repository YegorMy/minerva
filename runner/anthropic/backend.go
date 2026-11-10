// Package anthropic implements runner.Backend over the native Anthropic Messages API. STUB.
package anthropic

import (
	"context"
	"errors"
	"net/http"
	"time"

	"aluna/minerva/runner"
)

const (
	Kind                    = "anthropic"
	AdapterVersion          = "anthropic/1"
	DefaultBaseURL          = "https://api.anthropic.com"
	DefaultAPIVersion       = "2026-10-21"
	ThinkingAdaptiveOmitted = "adaptive-omitted"
	RefusalBillingPolicy    = "anthropic-refusal-billing/2026-11-10"
)

// Options configures a Backend.
type Options struct {
	Profile          runner.Profile
	APIKey           string
	HTTPClient       *http.Client
	BaseURL          string
	MaxRequestBytes  int
	MaxResponseBytes int
	ClientTimeout    time.Duration
}

// Backend is safe for concurrent use.
type Backend struct{ profile runner.Profile }

var _ runner.Backend = (*Backend)(nil)

// New validates o and builds a Backend. It sends nothing.
func New(o Options) (*Backend, error) { return nil, errors.New("not implemented") }

func (b *Backend) Profile() runner.Profile { return b.profile }

func (b *Backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
}
