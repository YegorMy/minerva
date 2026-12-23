package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/YegorMy/minerva/source"
)

func TestInspectProgressModesPreserveJSON(t *testing.T) {
	input := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(input, []byte(`{"uuid":"u","sessionId":"s","type":"user","message":{"role":"user","content":"secret-not-in-progress"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"auto", "always", "never"} {
		t.Run(mode, func(t *testing.T) {
			var out, stderr bytes.Buffer
			if err := execute([]string{"inspect", "--provider", "claude", "--path", input, "--progress", mode}, &out, &stderr); err != nil {
				t.Fatal(err)
			}
			var manifest source.Manifest
			if err := json.Unmarshal(out.Bytes(), &manifest); err != nil || manifest.Files != 1 {
				t.Fatalf("progress corrupted stdout: %s %v", out.String(), err)
			}
			if strings.Contains(stderr.String(), "secret-not-in-progress") {
				t.Fatal("progress exposed content")
			}
			if mode == "never" {
				if stderr.Len() != 0 {
					t.Fatal("never mode wrote progress")
				}
				return
			}
			if !strings.Contains(stderr.String(), "Inspection complete") {
				t.Fatalf("missing final status: %s", stderr.String())
			}
			if mode == "auto" && strings.ContainsAny(stderr.String(), "\r\x1b") {
				t.Fatal("nonterminal output contains animation")
			}
			if mode == "always" && !strings.Contains(stderr.String(), "\r\x1b[2K") {
				t.Fatal("always mode did not animate")
			}
		})
	}
}

func TestInvalidProgressDoesNotTouchInputsOrData(t *testing.T) {
	for _, command := range []string{"inspect", "import"} {
		data := filepath.Join(t.TempDir(), "not-created")
		args := []string{"--data", data, command, "--provider", "claude", "--path", "/does-not-exist", "--progress", "bad-secret-value"}
		if command == "import" {
			args = append(args, "--origin", "test", "--space", "private")
		}
		var out, stderr bytes.Buffer
		err := execute(args, &out, &stderr)
		if err == nil || strings.Contains(err.Error(), "bad-secret-value") || stderr.Len() != 0 || out.Len() != 0 {
			t.Fatalf("invalid progress handling: %v", err)
		}
		if _, err := os.Stat(data); !os.IsNotExist(err) {
			t.Fatal("invalid option touched data")
		}
	}
}

type synchronizedProgressWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	writes chan struct{}
}

func (w *synchronizedProgressWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(b)
	w.mu.Unlock()
	select {
	case w.writes <- struct{}{}:
	default:
	}
	return n, err
}
func (w *synchronizedProgressWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestSpinnerHasHeartbeatAndJoinsOnFinish(t *testing.T) {
	w := &synchronizedProgressWriter{writes: make(chan struct{}, 16)}
	_, finish := startProgress(context.Background(), w, "inspect", "always")
	defer finish(nil)
	// The first write is immediate; the second needs a heartbeat, without any
	// source progress events. A slow file must not make the terminal look frozen.
	for range 2 {
		select {
		case <-w.writes:
		case <-time.After(2 * time.Second):
			t.Fatal("missing spinner heartbeat")
		}
	}
	finish(context.Canceled)
	if !strings.Contains(w.String(), "Inspection cancelled") {
		t.Fatalf("missing cancelled status: %s", w.String())
	}
}

func TestProgressSanitizesFilenamesAndUnknownTotals(t *testing.T) {
	var output bytes.Buffer
	p := &progressDisplay{writer: &output, action: "inspect", width: 80, started: time.Now(), state: source.Progress{Phase: source.Capturing, File: "project/bad\n\x1b[2J.jsonl", FilesTotal: 1, BytesDone: 1024}}
	p.render(time.Now(), "")
	if strings.ContainsAny(output.String(), "\r\x1b") || strings.Contains(output.String(), "bad\n") {
		t.Fatal("filename injected terminal controls")
	}
	if strings.Contains(output.String(), "%") {
		t.Fatal("invented percentage for unknown byte total")
	}
}

type failingProgressWriter struct{}

func (failingProgressWriter) Write([]byte) (int, error) {
	return 0, errors.New("closed progress stream")
}

func TestOptionalProgressWriteFailureDoesNotFailInspection(t *testing.T) {
	input := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(input, []byte(`{"type":"user","sessionId":"s","message":{"role":"user","content":"test"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := execute([]string{"inspect", "--provider", "claude", "--path", input}, io.Discard, failingProgressWriter{}); err != nil {
		t.Fatal(err)
	}
}
