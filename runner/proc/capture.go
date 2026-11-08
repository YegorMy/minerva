package proc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type captureKey struct{}

type capture struct{ dir, label string }

// WithCapture asks Run to write the raw stdout of each process run to
// dir/<label>.<spec.Backend>.stdout and a small meta JSON next to it. It is for synthetic
// smoke runs only: stdout may contain model output. Stderr content is never written.
func WithCapture(ctx context.Context, dir, label string) context.Context {
	return context.WithValue(ctx, captureKey{}, capture{dir: dir, label: label})
}

var labelRE = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type captureMeta struct {
	Backend      string   `json:"backend"`
	Argv         []string `json:"argv"` // values of RedactFlags replaced by sha256
	StdinBytes   int      `json:"stdin_bytes"`
	StdinSHA256  string   `json:"stdin_sha256"`
	Outcome      Outcome  `json:"outcome"`
	Started      bool     `json:"started"`
	ExitCode     int      `json:"exit_code"`
	Signaled     bool     `json:"signaled"`
	DurationMS   int64    `json:"duration_ms"`
	StdoutBytes  int      `json:"stdout_bytes"`
	StdoutSHA256 string   `json:"stdout_sha256"`
	StderrBytes  int64    `json:"stderr_bytes"`
	StderrSHA256 string   `json:"stderr_sha256"`
	StderrClass  string   `json:"stderr_class"`
}

func redactArgv(args []string, flags []string, work string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = strings.ReplaceAll(a, work, "<WORKDIR>")
		if i > 0 {
			for _, f := range flags {
				if args[i-1] == f {
					out[i] = "sha256:" + shaHex([]byte(a))
				}
			}
		}
	}
	return out
}

// writeCapture is best-effort: a failure never changes the run result.
func writeCapture(c capture, spec Spec, args []string, work string, res Result, d time.Duration) {
	if c.dir == "" {
		return
	}
	if os.MkdirAll(c.dir, 0o700) != nil {
		return
	}
	base := filepath.Join(c.dir, labelRE.ReplaceAllString(c.label, "_")+"."+labelRE.ReplaceAllString(spec.Backend, "_"))
	_ = os.WriteFile(base+".stdout", res.Stdout, 0o600)
	m := captureMeta{Backend: spec.Backend, Argv: redactArgv(args, spec.RedactFlags, work),
		StdinBytes: len(spec.Stdin), StdinSHA256: shaHex(spec.Stdin), Outcome: res.Outcome, Started: res.Started,
		ExitCode: res.ExitCode, Signaled: res.Signaled, DurationMS: d.Milliseconds(),
		StdoutBytes: len(res.Stdout), StdoutSHA256: shaHex(res.Stdout),
		StderrBytes: res.Stderr.Bytes, StderrSHA256: res.Stderr.SHA256, StderrClass: res.Stderr.Class}
	if b, err := json.MarshalIndent(m, "", "  "); err == nil {
		_ = os.WriteFile(base+".meta.json", append(b, '\n'), 0o600)
	}
}
