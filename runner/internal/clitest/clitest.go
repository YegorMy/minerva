// Package clitest writes fake executables for CLI backend tests.
package clitest

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Script writes an executable sh script into a temp dir and returns its absolute path.
func Script(t testing.TB, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "fakecli")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Fake is a fake CLI: "--version" prints version; any other invocation records its argv (one
// argument per line) and stdin into files, then runs onRun (sh code).
type Fake struct {
	Bin, ArgvFile, StdinFile string
}

// NewFake writes a Fake.
func NewFake(t testing.TB, version, onRun string) Fake {
	t.Helper()
	dir := t.TempDir()
	f := Fake{ArgvFile: filepath.Join(dir, "argv"), StdinFile: filepath.Join(dir, "stdin")}
	body := `if [ "$1" = "--version" ]; then echo '` + version + `'; exit 0; fi
printf '%s\n' "$@" > '` + f.ArgvFile + `'
cat > '` + f.StdinFile + `'
` + onRun
	f.Bin = Script(t, body)
	return f
}

// Argv returns the recorded arguments.
func (f Fake) Argv(t testing.TB) []string {
	t.Helper()
	b, err := os.ReadFile(f.ArgvFile)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.TrimSuffix(string(b), "\n")
	return strings.Split(s, "\n")
}

// Stdin returns the recorded stdin.
func (f Fake) Stdin(t testing.TB) string {
	t.Helper()
	b, err := os.ReadFile(f.StdinFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Alive reports whether pid still exists (zombies count as dead for our purposes only when
// reaped; a killed orphan is reparented and reaped by init).
func Alive(pid int) bool { return syscall.Kill(pid, 0) == nil }
