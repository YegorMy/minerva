package proc_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"aluna/minerva/runner/internal/clitest"
	"aluna/minerva/runner/proc"
)

func waitDead(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if !clitest.Alive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d still alive", pid)
}

func TestExitAndStdin(t *testing.T) {
	bin := clitest.Script(t, `cat; echo "secret stderr text" >&2; exit 0`)
	r := proc.Run(context.Background(), proc.Spec{Bin: bin, Stdin: []byte("hello")})
	if r.Outcome != proc.Exited || r.ExitCode != 0 || string(r.Stdout) != "hello" {
		t.Fatalf("%+v", r)
	}
	if r.Stderr.Bytes == 0 || len(r.Stderr.SHA256) != 64 || r.Stderr.Class != "other" {
		t.Fatalf("%+v", r.Stderr)
	}
}

func TestNotStarted(t *testing.T) {
	for _, bin := range []string{"relative/bin", "/nonexistent/bin"} {
		r := proc.Run(context.Background(), proc.Spec{Bin: bin})
		if r.Outcome != proc.NotStarted || r.Started {
			t.Fatalf("%s: %+v", bin, r)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := proc.Run(ctx, proc.Spec{Bin: clitest.Script(t, "exit 0")})
	if r.Outcome != proc.Cancelled || r.Started {
		t.Fatalf("%+v", r)
	}
}

func TestWorkDirFreshAndRemoved(t *testing.T) {
	bin := clitest.Script(t, `pwd; ls -A | wc -l; echo x > f; ls -ld . | cut -c1-10`)
	r := proc.Run(context.Background(), proc.Spec{Bin: bin})
	lines := strings.Fields(string(r.Stdout))
	if len(lines) != 3 || lines[1] != "0" || lines[2] != "drwx------" {
		t.Fatalf("%q", r.Stdout)
	}
	if _, err := os.Stat(lines[0]); !os.IsNotExist(err) {
		t.Fatalf("work dir not removed: %v", err)
	}
}

func TestEnvAllowlist(t *testing.T) {
	t.Setenv("MINERVA_SENTINEL_SECRET", "leak")
	t.Setenv("OPENAI_API_KEY", "sk-leak")
	t.Setenv("MINERVA_PASSED", "ok")
	bin := clitest.Script(t, `env`)
	r := proc.Run(context.Background(), proc.Spec{Bin: bin, PassEnv: []string{"MINERVA_PASSED"}, SetEnv: map[string]string{"X_SET": "1"}})
	out := string(r.Stdout)
	for _, bad := range []string{"MINERVA_SENTINEL_SECRET", "OPENAI_API_KEY", "leak"} {
		if strings.Contains(out, bad) {
			t.Fatalf("leaked %s in %s", bad, out)
		}
	}
	for _, want := range []string{"MINERVA_PASSED=ok", "X_SET=1", "TERM=dumb", "PATH="} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
}

func TestStdoutCap(t *testing.T) {
	bin := clitest.Script(t, `yes aaaaaaaaaaaaaaaa | head -c 100000; sleep 30`)
	start := time.Now()
	r := proc.Run(context.Background(), proc.Spec{Bin: bin, StdoutCap: 1000, Grace: 200 * time.Millisecond})
	if r.Outcome != proc.OutputTooLarge || len(r.Stdout) != 1000 || time.Since(start) > 10*time.Second {
		t.Fatalf("%v %d %v", r.Outcome, len(r.Stdout), time.Since(start))
	}
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	pidfile := t.TempDir() + "/pid"
	bin := clitest.Script(t, `sleep 300 & echo $! > '`+pidfile+`'; sleep 300`)
	r := proc.Run(context.Background(), proc.Spec{Bin: bin, Timeout: 300 * time.Millisecond, Grace: 200 * time.Millisecond})
	if r.Outcome != proc.TimedOut || !r.Started {
		t.Fatalf("%+v", r)
	}
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	waitDead(t, pid)
}

func TestSigtermIgnoredStillKilled(t *testing.T) {
	pidfile := t.TempDir() + "/pid"
	bin := clitest.Script(t, `trap '' TERM; (trap '' TERM; sleep 300) & echo $! > '`+pidfile+`'; sleep 300`)
	r := proc.Run(context.Background(), proc.Spec{Bin: bin, Timeout: 200 * time.Millisecond, Grace: 200 * time.Millisecond})
	if r.Outcome != proc.TimedOut {
		t.Fatalf("%+v", r)
	}
	b, _ := os.ReadFile(pidfile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	waitDead(t, pid)
}

func TestCancelAfterStart(t *testing.T) {
	pidfile := t.TempDir() + "/pid"
	bin := clitest.Script(t, `sleep 300 & echo $! > '`+pidfile+`'; wait`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	r := proc.Run(ctx, proc.Spec{Bin: bin, Grace: 200 * time.Millisecond})
	if r.Outcome != proc.Cancelled || !r.Started {
		t.Fatalf("%+v", r)
	}
	b, _ := os.ReadFile(pidfile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	waitDead(t, pid)
}

func TestContextDeadlineIsTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r := proc.Run(ctx, proc.Spec{Bin: clitest.Script(t, `sleep 300`), Grace: 100 * time.Millisecond})
	if r.Outcome != proc.TimedOut {
		t.Fatalf("%+v", r)
	}
}

func TestStderrClassAndNoText(t *testing.T) {
	bin := clitest.Script(t, `echo "Error: not logged in, please login" >&2; exit 1`)
	r := proc.Run(context.Background(), proc.Spec{Bin: bin})
	if r.ExitCode != 1 || r.Stderr.Class != "auth" {
		t.Fatalf("%+v", r)
	}
}

func TestVersion(t *testing.T) {
	f := clitest.NewFake(t, "2.1.319 (Claude Code)", "")
	if err := proc.CheckVersion(context.Background(), f.Bin, "2.1.319", nil); err != nil {
		t.Fatal(err)
	}
	if err := proc.CheckVersion(context.Background(), f.Bin, "2.1.31", nil); err == nil {
		t.Fatal("prefix must not match")
	}
	if err := proc.CheckVersion(context.Background(), f.Bin, "9.9.9", nil); err == nil || !strings.Contains(err.Error(), "2.1.319") {
		t.Fatalf("%v", err)
	}
}
