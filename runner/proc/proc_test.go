package proc_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner/internal/clitest"
	"github.com/YegorMy/minerva/runner/proc"
)

func waitDead(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 250; i++ {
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
	r := proc.Run(context.Background(), proc.Spec{Bin: bin, Timeout: 800 * time.Millisecond, Grace: 200 * time.Millisecond})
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
	r := proc.Run(context.Background(), proc.Spec{Bin: bin, Timeout: 800 * time.Millisecond, Grace: 200 * time.Millisecond})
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
	defer cancel()
	pidc := make(chan int, 1)
	go func() { // readiness: the child's PID was written and parsed; only then cancel
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			b, _ := os.ReadFile(pidfile)
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				pidc <- pid
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		pidc <- 0
		cancel()
	}()
	r := proc.Run(ctx, proc.Spec{Bin: bin, Grace: 200 * time.Millisecond})
	pid := <-pidc
	if pid <= 0 {
		t.Fatalf("child never reported a PID: %+v", r)
	}
	if r.Outcome != proc.Cancelled || !r.Started {
		t.Fatalf("%+v", r)
	}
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

func TestCaptureWritesStdoutAndRedactedMeta(t *testing.T) {
	bin := clitest.Script(t, `cat >/dev/null; echo raw-output; echo secret-stderr-text >&2`)
	dir := t.TempDir() + "/cap"
	ctx := proc.WithCapture(context.Background(), dir, "plain_json")
	r := proc.Run(ctx, proc.Spec{Bin: bin, Backend: "fake", Args: []string{"--system-prompt", "TOP SECRET PROMPT", "--model", "m"},
		RedactFlags: []string{"--system-prompt"}, Stdin: []byte("the input")})
	if r.ExitCode != 0 {
		t.Fatal(r)
	}
	out, err := os.ReadFile(dir + "/plain_json.fake.stdout")
	if err != nil || string(out) != "raw-output\n" {
		t.Fatalf("%v %q", err, out)
	}
	meta, _ := os.ReadFile(dir + "/plain_json.fake.meta.json")
	m := string(meta)
	for _, bad := range []string{"TOP SECRET", "the input", "secret-stderr-text"} {
		if strings.Contains(m, bad) {
			t.Fatalf("meta leaks %q: %s", bad, m)
		}
	}
	if !strings.Contains(m, `"sha256:`) || !strings.Contains(m, `"--model"`) || !strings.Contains(m, `"stderr_class"`) {
		t.Fatal(m)
	}
	for _, f := range []string{dir, dir + "/plain_json.fake.stdout"} {
		st, _ := os.Stat(f)
		if st.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s mode %v", f, st.Mode())
		}
	}
}

func TestNoCaptureByDefault(t *testing.T) {
	dir := t.TempDir()
	proc.Run(context.Background(), proc.Spec{Bin: clitest.Script(t, `echo x`), Backend: "fake"})
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatal("unexpected files")
	}
}
