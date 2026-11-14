package main

import (
	"aluna/minerva/model"
	"aluna/minerva/source"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFlagErrorsAreSafeAndNonzero(t *testing.T) {
	var out, stderr bytes.Buffer
	data := filepath.Join(t.TempDir(), "not-created")
	err := execute([]string{"--data", data, "search", "--space", "x", "--query", "secret", "--limit", "-1"}, &out, &stderr)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(stderr.String()+err.Error(), "secret") {
		t.Fatal("error leaked query content")
	}
	if out.Len() != 0 {
		t.Fatalf("unexpected stdout: %s", out.String())
	}
	if _, e := os.Stat(data); !os.IsNotExist(e) {
		t.Fatalf("invalid invocation touched data dir: %v", e)
	}
}

func TestDeleteRequiresConfirm(t *testing.T) {
	var out, stderr bytes.Buffer
	err := execute([]string{"--data", filepath.Join(t.TempDir(), "not-created"), "delete", "--artifact", "art"}, &out, &stderr)
	if err == nil || !strings.Contains(err.Error(), "--confirm") {
		t.Fatalf("got %v", err)
	}
}

func TestHelpListsChatGPTProvider(t *testing.T) {
	for _, path := range [][]string{{}, {"inspect"}, {"import"}} {
		var out, stderr bytes.Buffer
		if e := execute(append(append([]string{"--data", filepath.Join(t.TempDir(), "none")}, path...), "--help"), &out, &stderr); e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(strings.ToLower(out.String()), "chatgpt") {
			t.Fatalf("help %v omits chatgpt provider", path)
		}
	}
	var out, stderr bytes.Buffer
	if e := execute([]string{}, &out, &stderr); e == nil {
		_ = e
	}
	if e := execute([]string{"inspect", "--provider", "nope", "--path", "x"}, &out, &stderr); e == nil || !strings.Contains(e.Error(), "chatgpt") {
		t.Fatalf("provider validation message: %v", e)
	}
}

func TestAllHelpPathsAreSideEffectFree(t *testing.T) {
	r := newRig(t)
	paths := [][]string{{}, {"inspect"}, {"import"}, {"import", "recover"}, {"search"}, {"open"}, {"memory"}, {"memory", "index"}, {"memory", "index", "build"}, {"memory", "write"}, {"memory", "history"}, {"memory", "recall"}, {"memory", "evidence"}, {"evidence", "open"}, {"index"}, {"index", "rebuild"}, {"evidence"}, {"evidence", "build"}, {"evidence", "search"}, {"runner"}, {"runner", "run"}, {"runner", "smoke"}, {"extract"}, {"extract", "run"}, {"extract", "status"}, {"extract", "queue"}, {"extract", "resume"}, {"extract", "batch"}, {"extract", "batch", "prepare"}, {"extract", "batch", "submit"}, {"extract", "batch", "poll"}, {"extract", "batch", "collect"}, {"delete"}, {"backup"}, {"restore"}, {"export"}, {"source"}, {"source", "project"}, {"source", "project", "verify"}, {"source", "scope"}}
	for _, path := range paths {
		for _, h := range []string{"--help", "-h"} {
			t.Run(strings.Join(append(append([]string{}, path...), h), "/"), func(t *testing.T) {
				data := filepath.Join(t.TempDir(), "must-not-exist")
				args := append([]string{"--data", data}, path...)
				args = append(args, h)
				var out, stderr bytes.Buffer
				if e := executeWith(args, &out, &stderr, r.deps); e != nil {
					t.Fatal(e)
				}
				if out.Len() == 0 {
					t.Fatal("empty help")
				}
				if stderr.Len() != 0 {
					t.Fatal("help started progress or wrote diagnostics")
				}
				name := strings.Join(path, " ")
				if name == "" {
					name = "root"
				}
				if !strings.Contains(out.String(), commandHelp[name].summary) {
					t.Fatalf("wrong help page for %s: %s", name, out.String())
				}
				for _, token := range extractHelpWant[name] {
					if !strings.Contains(out.String(), token) {
						t.Errorf("%s help lacks %q", name, token)
					}
				}
				if r.runCalls+r.statusCalls+r.genBuilt != 0 {
					t.Fatal("help reached an extraction dependency")
				}
				if name == "inspect" || name == "import" {
					if !strings.Contains(out.String(), "text_coverage") {
						t.Fatal("help omitted message text coverage")
					}
				}
				if (name == "extract batch poll" || name == "extract batch collect") && !strings.Contains(out.String(), "batch_fetch_retryable") {
					t.Fatal("help omitted fetch retry contract")
				}
				if _, e := os.Stat(data); !os.IsNotExist(e) {
					t.Fatalf("help touched data dir: %v", e)
				}
			})
		}
	}
}

func TestCLIRealSQLiteRoundTripAndRawOutput(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	input := filepath.Join(dir, "session.jsonl")
	line := ` { "uuid":"u1", "sessionId":"s", "type":"user", "message":{"role":"user","content":"helpverified original passage"} } `
	if err := os.WriteFile(input, []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(data string, args ...string) []byte {
		t.Helper()
		var out, stderr bytes.Buffer
		if err := execute(append([]string{"--data", data}, args...), &out, &stderr); err != nil {
			t.Fatal(err)
		}
		return append([]byte(nil), out.Bytes()...)
	}
	run(data, "import", "--provider", "claude", "--path", input, "--origin", "test", "--space", "private")
	var page model.SearchPage
	if err := json.Unmarshal(run(data, "search", "--space", "private", "--query", "helpverified"), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Results) != 1 {
		t.Fatal("missing CLI search result")
	}
	if got := string(run(data, "open", "--event", page.Results[0].Ref.EventID, "--raw")); got != line {
		t.Fatalf("raw bytes changed: %q", got)
	}
	export := filepath.Join(dir, "portable.jsonl")
	run(data, "export", "--space", "private", "--to", export)
	if info, err := os.Stat(export); err != nil || info.Size() == 0 {
		t.Fatalf("empty export: %v", err)
	}
	backup := filepath.Join(dir, "backup")
	run(data, "backup", "--to", backup)
	restored := filepath.Join(dir, "restored")
	run(restored, "restore", "--from", backup, "--journal", filepath.Join(data, "deletions.jsonl"))
	if got := string(run(restored, "open", "--event", page.Results[0].Ref.EventID, "--raw")); got != line {
		t.Fatal("CLI restore changed source")
	}
}

func TestMalformedArgsDoNotCreateDataDirectory(t *testing.T) {
	for _, args := range [][]string{{"search", "--space", "x", "--query", "secret", "--limit", "-1"}, {"import", "--provider", "claude"}, {"delete", "--artifact", "x"}, {"memory", "write"}, {"index", "bad"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			data := filepath.Join(t.TempDir(), "missing")
			all := append([]string{"--data", data}, args...)
			var out, stderr bytes.Buffer
			if e := execute(all, &out, &stderr); e == nil {
				t.Fatal("expected error")
			}
			if _, e := os.Stat(data); !os.IsNotExist(e) {
				t.Fatalf("invalid invocation touched data dir: %v", e)
			}
		})
	}
}

func TestInspectNeedsExplicitSource(t *testing.T) {
	var out, stderr bytes.Buffer
	err := execute([]string{"inspect", "--provider", "claude"}, &out, &stderr)
	if err == nil {
		t.Fatal("expected required path error")
	}
}

func TestCLIInspectAndImportReportSkippedSymlinks(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "transcripts")
	if err := os.Mkdir(input, 0700); err != nil {
		t.Fatal(err)
	}
	line := `{"uuid":"u1","sessionId":"s","type":"user","message":{"role":"user","content":"localavailable"}}`
	if err := os.WriteFile(filepath.Join(input, "session.jsonl"), []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "private.jsonl")
	if err := os.WriteFile(outside, []byte("not JSON; must never be parsed or copied"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(input, "linked.jsonl")); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	run := func(args ...string) []byte {
		t.Helper()
		var out, stderr bytes.Buffer
		if err := execute(append([]string{"--data", data}, args...), &out, &stderr); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	var manifest source.Manifest
	inspected := run("inspect", "--provider", "claude", "--path", input)
	if err := json.Unmarshal(inspected, &manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatal("inspection opened the data directory")
	}
	if manifest.Files != 1 || strings.Contains(string(inspected), outside) {
		t.Fatalf("unsafe capture report: %s", inspected)
	}
	found := false
	for _, warning := range manifest.Warnings {
		if warning.Code == "skipped_symlink" && warning.File == "linked.jsonl" {
			found = true
		}
	}
	if !found {
		t.Fatalf("inspection lost skipped-entry diagnostic: %+v", manifest)
	}
	var receipt model.ImportReceipt
	if err := json.Unmarshal(run("import", "--provider", "claude", "--path", input, "--origin", "test", "--space", "private"), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Created != 1 || receipt.Warnings < 1 {
		t.Fatalf("unexpected import coverage: %+v", receipt)
	}
	var help, stderr bytes.Buffer
	if err := execute([]string{"inspect", "--help"}, &help, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(help.String(), "skipped_symlink") {
		t.Fatal("inspection help omitted capture policy")
	}
}

func TestRootHelpDescribesEmbeddingEndpointCalls(t *testing.T) {
	var out, stderr bytes.Buffer
	if err := execute([]string{"--help"}, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	h := out.String()
	if strings.Contains(h, "No network listener or inference calls") || !strings.Contains(h, "--allow-hosted") {
		t.Fatalf("stale root network statement: %s", h)
	}
}

func TestExportHelpStatesWrittenFormatVersion(t *testing.T) {
	var out, stderr bytes.Buffer
	if err := execute([]string{"export", "--help"}, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "minerva-jsonl v3") || strings.Contains(out.String(), "jsonl v1") {
		t.Fatalf("export help: %s", out.String())
	}
}
