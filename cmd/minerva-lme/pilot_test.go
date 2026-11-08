package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestPilotHelpAndUsageDoNoIO(t *testing.T) {
	for _, c := range []string{"pilot-manifest", "pilot-validate", "dev-check", "pilot-run", "pilot-report"} {
		var b bytes.Buffer
		if err := run(context.Background(), []string{c, "--help"}, &b); err != nil || !strings.Contains(b.String(), "dev-check") {
			t.Fatalf("%s: %v %q", c, err, b.String())
		}
		if err := run(context.Background(), []string{c}, &b); err == nil {
			t.Fatalf("%s without arguments must fail before any IO", c)
		}
	}
	var b bytes.Buffer
	if err := run(context.Background(), []string{"--help"}, &b); err != nil || !strings.Contains(b.String(), "pilot-run") {
		t.Fatal("root help must list the pilot commands")
	}
	if err := run(context.Background(), []string{"pilot-validate", "--manifest", "/nonexistent/manifest.json"}, &b); err == nil {
		t.Fatal("missing manifest accepted")
	}
}
