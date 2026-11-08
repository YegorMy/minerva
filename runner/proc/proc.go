// Package proc is a bounded process executor for CLI-based runner backends. It starts one
// fixed-argv program (never through a shell) in a fresh private working directory with an
// explicit environment allowlist, bounds its stdout, never returns stderr text, and kills the
// whole process group on timeout, cancellation or output overflow.
package proc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Defaults.
const (
	DefaultStdoutCap = 8 << 20
	DefaultGrace     = 2 * time.Second
	stderrHeadBytes  = 8 << 10
)

// Outcome says how the process ended, from the executor's point of view.
type Outcome string

const (
	// Exited: the process ran and exited by itself (see ExitCode; 0 is success).
	Exited Outcome = "exited"
	// NotStarted: the program never ran, so nothing can have reached a provider.
	NotStarted Outcome = "not_started"
	// Cancelled: the caller's context was cancelled after start.
	Cancelled Outcome = "cancelled"
	// TimedOut: the deadline (context deadline or Spec.Timeout) passed after start.
	TimedOut Outcome = "timed_out"
	// OutputTooLarge: stdout exceeded the cap; the process group was killed.
	OutputTooLarge Outcome = "output_too_large"
)

// Spec describes one execution.
type Spec struct {
	Bin   string   // absolute path
	Args  []string // fixed argv without argv[0]
	Stdin []byte
	// Files are written (0600) into the fresh working directory before start; keys are bare
	// file names. Their absolute paths are available to args through ArgsFunc.
	Files map[string][]byte
	// ArgsFunc, when set, replaces Args and receives the working directory.
	ArgsFunc func(workDir string) []string
	// PassEnv names extra variables inherited from the parent (beyond the base allowlist).
	PassEnv []string
	// SetEnv are explicit KEY=VALUE additions.
	SetEnv map[string]string
	// Timeout is an extra bound on top of the context; zero means context only.
	// Backend names the caller for capture file names; RedactFlags lists argv flags whose
	// following value is replaced by its sha256 in capture meta (prompts, schemas).
	Backend     string
	RedactFlags []string
	Timeout     time.Duration
	StdoutCap   int           // zero selects DefaultStdoutCap
	Grace       time.Duration // SIGTERM to SIGKILL; zero selects DefaultGrace
}

// StderrInfo is everything kept about stderr: never the text itself.
type StderrInfo struct {
	Bytes  int64
	SHA256 string // hex of the whole stream, "" when empty
	Class  string // empty, auth, rate_limit, network, usage or other
}

// Result is the outcome of Run.
type Result struct {
	Outcome  Outcome
	Started  bool
	ExitCode int // meaningful for Exited; -1 when killed by a signal
	Signaled bool
	Stdout   []byte
	Stderr   StderrInfo
	Reason   string // short, fixed-vocabulary text, safe to log
}

// baseEnv are the variables inherited from the parent when set.
var baseEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL"}

var envNameRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// ValidEnvName reports whether name is acceptable for Spec.PassEnv.
func ValidEnvName(name string) bool { return envNameRE.MatchString(name) }

func buildEnv(spec Spec, workDir string) []string {
	var env []string
	seen := map[string]bool{}
	add := func(k, v string) {
		if !seen[k] {
			seen[k] = true
			env = append(env, k+"="+v)
		}
	}
	for k, v := range spec.SetEnv {
		add(k, v)
	}
	add("TERM", "dumb")
	add("TMPDIR", workDir) // private scratch, removed after the run
	for _, k := range append(append([]string{}, baseEnv...), spec.PassEnv...) {
		if !ValidEnvName(k) {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			add(k, v)
		}
	}
	return env
}

type capWriter struct {
	buf  bytes.Buffer
	cap  int
	over chan struct{}
	once sync.Once
}

func (w *capWriter) Write(p []byte) (int, error) {
	room := w.cap - w.buf.Len()
	if len(p) > room {
		if room > 0 {
			w.buf.Write(p[:room])
		}
		w.once.Do(func() { close(w.over) })
		return len(p), nil // keep draining so the child never blocks before the kill
	}
	w.buf.Write(p)
	return len(p), nil
}

type errSink struct {
	n    int64
	h    interface{ Write([]byte) (int, error) }
	sum  func() []byte
	head []byte
}

func newErrSink() *errSink {
	h := sha256.New()
	return &errSink{h: h, sum: func() []byte { return h.Sum(nil) }}
}

func (s *errSink) Write(p []byte) (int, error) {
	s.n += int64(len(p))
	s.h.Write(p)
	if room := stderrHeadBytes - len(s.head); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		s.head = append(s.head, p[:room]...)
	}
	return len(p), nil
}

func (s *errSink) info() StderrInfo {
	if s.n == 0 {
		return StderrInfo{Class: "empty"}
	}
	return StderrInfo{Bytes: s.n, SHA256: hex.EncodeToString(s.sum()), Class: classify(s.head)}
}

func classify(head []byte) string {
	t := strings.ToLower(string(head))
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(t, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("unauthorized", "not logged in", "log in", "login", "api key", "authenticat", "401", "403"):
		return "auth"
	case has("rate limit", "rate_limit", "429", "quota", "overloaded", "capacity"):
		return "rate_limit"
	case has("econnrefused", "enotfound", "network", "dns", "connection", "timed out"):
		return "network"
	case has("unknown option", "unknown flag", "unknown argument", "unrecognized", "usage:"):
		return "usage"
	}
	return "other"
}

func notStarted(reason string) Result {
	return Result{Outcome: NotStarted, ExitCode: -1, Reason: reason, Stderr: StderrInfo{Class: "empty"}}
}

// Run executes spec once. It never retries and never returns stderr text. If ctx carries
// WithCapture, the raw stdout and a redacted meta file are written best-effort.
func Run(ctx context.Context, spec Spec) Result {
	start := time.Now()
	var seenArgs []string
	var seenWork string
	res := run(ctx, spec, func(args []string, work string) { seenArgs, seenWork = args, work })
	if c, ok := ctx.Value(captureKey{}).(capture); ok {
		writeCapture(c, spec, seenArgs, seenWork, res, time.Since(start))
	}
	return res
}

func run(ctx context.Context, spec Spec, saw func([]string, string)) Result {
	if !filepath.IsAbs(spec.Bin) {
		return notStarted("binary path is not absolute")
	}
	if st, err := os.Stat(spec.Bin); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return notStarted("binary is missing or not executable")
	}
	if ctx.Err() != nil {
		r := notStarted("context done before start")
		r.Outcome = Cancelled
		return r
	}
	work, err := os.MkdirTemp("", "minerva-runner-")
	if err != nil {
		return notStarted("cannot create working directory")
	}
	defer os.RemoveAll(work)
	if err := os.Chmod(work, 0o700); err != nil {
		return notStarted("cannot secure working directory")
	}
	for name, data := range spec.Files {
		if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
			return notStarted("invalid staged file name")
		}
		if err := os.WriteFile(filepath.Join(work, name), data, 0o600); err != nil {
			return notStarted("cannot stage file")
		}
	}
	args := spec.Args
	if spec.ArgsFunc != nil {
		args = spec.ArgsFunc(work)
	}
	saw(args, work)
	grace := spec.Grace
	if grace <= 0 {
		grace = DefaultGrace
	}
	limit := spec.StdoutCap
	if limit <= 0 {
		limit = DefaultStdoutCap
	}

	out := &capWriter{cap: limit, over: make(chan struct{})}
	errs := newErrSink()
	cmd := exec.Command(spec.Bin, args...)
	cmd.Dir = work
	cmd.Env = buildEnv(spec, work)
	cmd.Stdin = bytes.NewReader(spec.Stdin)
	cmd.Stdout, cmd.Stderr = out, errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = grace
	if err := cmd.Start(); err != nil {
		return notStarted("process failed to start")
	}
	pid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var timeout <-chan time.Time
	if spec.Timeout > 0 {
		t := time.NewTimer(spec.Timeout)
		defer t.Stop()
		timeout = t.C
	}
	res := Result{Started: true}
	killGroup := func(sig syscall.Signal) { _ = syscall.Kill(-pid, sig) }
	stop := func() {
		killGroup(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(grace):
			killGroup(syscall.SIGKILL)
			<-done
			return
		}
		killGroup(syscall.SIGKILL) // leader gone: reap any group member that ignored SIGTERM
	}
	var waitErr error
	select {
	case waitErr = <-done:
		res.Outcome = Exited
		if errors.Is(waitErr, exec.ErrWaitDelay) {
			killGroup(syscall.SIGKILL) // an orphan kept the pipes open
		}
	case <-ctx.Done():
		stop()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Outcome, res.Reason = TimedOut, "deadline exceeded after start"
		} else {
			res.Outcome, res.Reason = Cancelled, "cancelled after start"
		}
	case <-timeout:
		stop()
		res.Outcome, res.Reason = TimedOut, "timeout after start"
	case <-out.over:
		stop()
		res.Outcome, res.Reason = OutputTooLarge, "stdout exceeded the cap"
	}
	res.ExitCode = -1
	if ps := cmd.ProcessState; ps != nil {
		res.ExitCode = ps.ExitCode()
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			res.Signaled = true
		}
	}
	if res.Outcome == Exited && res.Signaled {
		res.Reason = "killed by a signal"
	}
	if res.Outcome == Exited && out.buf.Len() >= limit {
		// exactly at the cap is fine; beyond it out.over fired (possibly raced with exit)
		select {
		case <-out.over:
			res.Outcome, res.Reason = OutputTooLarge, "stdout exceeded the cap"
		default:
		}
	}
	res.Stdout = append([]byte(nil), out.buf.Bytes()...)
	res.Stderr = errs.info()
	return res
}

// ParseVersion reports whether the output of "--version" contains pinned as a whole
// whitespace-separated token. observed is a bounded, printable excerpt for diagnostics.
func ParseVersion(out []byte, pinned string) (observed string, ok bool) {
	s := string(out)
	if len(s) > 64 {
		s = s[:64]
	}
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	observed = strings.TrimSpace(b.String())
	for _, tok := range strings.Fields(string(out)) {
		if tok == pinned {
			return observed, true
		}
	}
	return observed, false
}

// CheckVersion runs "<bin> --version" through Run and requires the pinned version.
func CheckVersion(ctx context.Context, bin, pinned string, passEnv []string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r := Run(ctx, Spec{Bin: bin, Args: []string{"--version"}, PassEnv: passEnv, StdoutCap: 4 << 10})
	if r.Outcome != Exited || r.ExitCode != 0 {
		return fmt.Errorf("version probe did not complete (%s, exit %d)", r.Outcome, r.ExitCode)
	}
	if obs, ok := ParseVersion(r.Stdout, pinned); !ok {
		return fmt.Errorf("version mismatch: want %s, observed %q", pinned, obs)
	}
	return nil
}

// CheckVersionExact runs "<bin> --version" and requires the whole trimmed output to equal one
// of the accepted strings (no prefix or token matching).
func CheckVersionExact(ctx context.Context, bin string, passEnv []string, accepted ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r := Run(ctx, Spec{Bin: bin, Args: []string{"--version"}, PassEnv: passEnv, StdoutCap: 4 << 10})
	if r.Outcome != Exited || r.ExitCode != 0 {
		return fmt.Errorf("version probe did not complete (%s, exit %d)", r.Outcome, r.ExitCode)
	}
	out := strings.TrimSpace(string(r.Stdout))
	for _, a := range accepted {
		if out == a {
			return nil
		}
	}
	obs, _ := ParseVersion(r.Stdout, "")
	return fmt.Errorf("version mismatch: want one of %q, observed %q", accepted, obs)
}
