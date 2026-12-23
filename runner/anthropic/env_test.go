package anthropic_test

import (
	"testing"

	"github.com/YegorMy/minerva/runner"
)

// A01 (backend half): ambient ANTHROPIC_* variables never change endpoint, auth or headers.
func TestPoisonedAmbientEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "poison-ambient-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "poison-ambient-token")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Poison: 1\nAuthorization: Bearer poison")
	t.Setenv("ANTHROPIC_PROFILE", "does-not-exist")
	t.Setenv("ANTHROPIC_WEBHOOK_SIGNING_KEY", "poison-webhook")
	t.Setenv("ANTHROPIC_FEDERATION_RULE_ID", "poison")
	t.Setenv("ANTHROPIC_IDENTITY_TOKEN", "poison")
	f := okFake(t)
	res := run(t, newBackend(t, f))
	if res.Status != runner.StatusOK {
		t.Fatalf("status %s %s", res.Status, res.ErrorCode)
	}
	c := f.last(t)
	if c.Header.Get("Authorization") != "Bearer "+dummyKey {
		t.Fatalf("authorization header %q", c.Header.Get("Authorization"))
	}
	if c.Header.Get("X-Api-Key") != "" || c.Header.Get("X-Poison") != "" {
		t.Fatalf("ambient header leaked: %v", c.Header)
	}
	if c.Header.Get("Anthropic-Version") != "2026-10-21" {
		t.Fatalf("version %q", c.Header.Get("Anthropic-Version"))
	}
	for k, v := range c.Header {
		for _, s := range v {
			if s == "poison-ambient-key" || s == "poison-ambient-token" || s == "poison-webhook" {
				t.Fatalf("poison in header %s", k)
			}
		}
	}
}
