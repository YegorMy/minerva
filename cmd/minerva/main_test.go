package main

import (
	"bytes"
	"encoding/json"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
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

func TestOverviewTimeZone(t *testing.T) {
	for _, name := range []string{"owner", "serve", "source search", "source timeline"} {
		var o commandOptions
		flags := commandFlags(name, &o)
		if flags.Lookup("time-zone") == nil || flags.Parse([]string{"--time-zone", "Bogus/Place"}) != nil || validate(name, o) == nil {
			t.Fatal(name, o)
		}
	}
	for _, tt := range []struct{ in, zone, want string }{
		{`{"space_id":"s"}`, "Europe/Moscow", "Europe/Moscow"},
		{`{"space_id":"s","time_zone":"UTC"}`, "Europe/Moscow", "UTC"},
		{`{"space_id":"s"}`, "", ""},
	} {
		req := overviewDefault(readRequest{Method: "context.overview", Params: []byte(tt.in)}, tt.zone)
		var out struct {
			TimeZone string `json:"time_zone"`
		}
		if json.Unmarshal(req.Params, &out) != nil || out.TimeZone != tt.want {
			t.Fatal(string(req.Params))
		}
	}
}

func TestVersionFlagPrintsOneLineWithoutStore(t *testing.T) {
	data := filepath.Join(t.TempDir(), "none")
	var out, diag bytes.Buffer
	if err := execute([]string{"--data", data, "--version"}, &out, &diag); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "minerva ") || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("version output %q", out.String())
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatalf("--version touched the data directory: %v", err)
	}
}

func TestHelpListsAlunaJournal(t *testing.T) {
	var owner commandOptions
	if commandFlags("owner", &owner).Lookup("aluna-root") == nil {
		t.Fatal("missing journal polling flag")
	}
	for _, args := range [][]string{{"--help"}, {"inspect", "--help"}, {"import", "--help"}, {"sync", "once", "--help"}} {
		var out, diag bytes.Buffer
		if err := execute(args, &out, &diag); err != nil || !strings.Contains(strings.ToLower(out.String()), "aluna") {
			t.Fatal(args, err, out.String())
		}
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
	paths := [][]string{{}, {"heap"}, {"heap", "build"}, {"heap", "status"}, {"heap", "node"}, {"heap", "node", "list"}, {"heap", "node", "open"}, {"heap", "path"}, {"sync"}, {"sync", "once"}, {"node"}, {"node", "list"}, {"node", "open"}, {"source"}, {"source", "search"}, {"source", "around"}, {"source", "timeline"}, {"init"}, {"owner"}, {"serve"}, {"mcp"}, {"compact-hook"}, {"inspect"}, {"import"}, {"import", "recover"}, {"search"}, {"open"}, {"memory"}, {"memory", "index"}, {"memory", "index", "build"}, {"memory", "write"}, {"memory", "history"}, {"memory", "status"}, {"memory", "recall"}, {"memory", "evidence"}, {"evidence", "open"}, {"index"}, {"index", "rebuild"}, {"evidence"}, {"evidence", "build"}, {"evidence", "search"}, {"runner"}, {"runner", "run"}, {"runner", "smoke"}, {"extract"}, {"extract", "run"}, {"extract", "status"}, {"extract", "queue"}, {"extract", "resume"}, {"extract", "batch"}, {"extract", "batch", "prepare"}, {"extract", "batch", "submit"}, {"extract", "batch", "poll"}, {"extract", "batch", "collect"}, {"delete"}, {"backup"}, {"restore"}, {"export"}}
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
				if (name == "heap node list" || name == "heap node open" || name == "heap path") && (!strings.Contains(out.String(), "single_message") || !strings.Contains(out.String(), "512")) {
					t.Fatal("missing single-message preview help")
				}
				if name == "owner" || name == "serve" || name == "memory recall" || name == "evidence search" {
					for _, word := range []string{"--rerank-config", "rerank-v1", "loopback"} {
						if !strings.Contains(out.String(), word) {
							t.Errorf("%s help lacks %q", name, word)
						}
					}
				}
				if name == "owner" && !strings.Contains(out.String(), "vectors in RAM") {
					t.Fatal("missing owner RAM warmup help")
				}
				if name == "evidence search" && !strings.Contains(out.String(), "64 distinct whole terms") {
					t.Fatal("missing lexical query limit")
				}
				if name == "sync once" && !strings.Contains(out.String(), "512 MiB") {
					t.Fatal("missing poll digest limit")
				}
				if name == "search" || name == "source search" {
					if !strings.Contains(out.String(), "eligible for the heap") {
						t.Fatal("missing heap eligibility in tier help")
					}
				}
				if name == "owner" {
					for _, word := range []string{"--claude-root", "--codex-root", "--space", "--origin", "--progress", "main sessions", "every minute", "every five minutes", "loopback", "error code and line number"} {
						if !strings.Contains(out.String(), word) {
							t.Errorf("owner help lacks %q", word)
						}
					}
				}
				if name == "mcp" {
					for _, word := range []string{"--pin-budget", "2000", "memory_memo", "omit session_id on write tools", "source.kind=owner_turn", "--agent", "assignee=self", "project_note_write", "action=edit", "action=restore", "project_note_read", "retired=true", "card_write", "card_read", "quotes=true", "--space", "--turn-file", "--areas", "transition_source", "task_history", "conversation_task_history", "current_conversation=true", "task_transition_source_correct", "context_mark", "evidence.event_id", "evidence.revision", "task_tag_edit", "conversation_tag_edit accepts conversation_id or current_conversation=true", "source_timeline also accepts current_conversation=true", "conversation_tag_list", "conversation_contexts", "message_marks", "urgent", "tag_ids", "task_list", "tag_name", "related_add", "related_remove", "heap_node_list", "heap_node_open", "heap_path"} {
						if !strings.Contains(out.String(), word) {
							t.Errorf("mcp help lacks %q", word)
						}
					}
				}
				if name == "serve" && !strings.Contains(out.String(), "task.conversation_history") {
					t.Fatal("missing conversation task history method")
				}
				if name == "serve" && (!strings.Contains(out.String(), "heap.node.list") || !strings.Contains(out.String(), "heap.node.open") || !strings.Contains(out.String(), "heap.path")) {
					t.Fatal("missing heap read methods")
				}
				if name == "serve" && !strings.Contains(out.String(), "conversation_tag.list") {
					t.Fatal("missing conversation tag read method")
				}
				if name == "source search" && (!strings.Contains(out.String(), "oldest") || !strings.Contains(out.String(), "newest")) {
					t.Fatal("missing chronological search help")
				}
				if (name == "source search" || name == "source timeline") && (!strings.Contains(out.String(), "YYYY-MM-DD") || !strings.Contains(out.String(), "--time-zone")) {
					t.Fatal("missing source calendar help")
				}
				if (name == "source search" || name == "source around") && !strings.Contains(out.String(), "author {participant, engine, model}") {
					t.Fatal("missing agent author help")
				}
				if name == "source timeline" || name == "source around" {
					for _, word := range []string{"branch_back", "before_boundary"} {
						if !strings.Contains(out.String(), word) {
							t.Errorf("%s help lacks %q", name, word)
						}
					}
				}
				if name == "source timeline" && (!strings.Contains(out.String(), "session_back") || !strings.Contains(out.String(), "next_before")) {
					t.Fatal("missing arrival paging help")
				}
				if (name == "search" || name == "source search") && (!strings.Contains(out.String(), "long") || !strings.Contains(out.String(), "short")) {
					t.Fatal("missing tier help")
				}
				if name == "evidence build" {
					for _, token := range []string{"--incremental", "v3", "100,000", "replanned", "schema, sha256, chunks", "unchanged=true", "reused_vectors", "older retired indexes"} {
						if !strings.Contains(out.String(), token) {
							t.Errorf("evidence build help lacks %q", token)
						}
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
	writePath := filepath.Join(dir, "belief.json")
	inputBelief := []byte(`{"space_id":"private","record_kind":"note","basis":"unsupported","status":"candidate","statement":"CLI belief survives backup","request_id":"cli-belief"}`)
	if err := os.WriteFile(writePath, inputBelief, 0600); err != nil {
		t.Fatal(err)
	}
	var first, replay model.BeliefReceipt
	if err := json.Unmarshal(run(data, "memory", "write", "--file", writePath), &first); err != nil || first.Replayed || first.Ref.Kind != model.RefBelief || first.Ref.Revision != 1 {
		t.Fatalf("first belief receipt: %+v %v", first, err)
	}
	if err := json.Unmarshal(run(data, "memory", "write", "--file", writePath), &replay); err != nil || !replay.Replayed || replay.Ref != first.Ref {
		t.Fatalf("replay belief receipt: %+v %v", replay, err)
	}
	checkHistory := func(root string) {
		t.Helper()
		var history []model.Belief
		if err := json.Unmarshal(run(root, "memory", "history", "--id", first.Ref.ID), &history); err != nil || len(history) != 1 || history[0].Statement != "CLI belief survives backup" || history[0].Legacy {
			t.Fatalf("belief history: %+v %v", history, err)
		}
	}
	checkHistory(data)
	// Retired input and invalid native shapes fail before opening even a new data directory.
	for _, body := range []string{`{"space_id":"private","kind":"note","status":"active","statement":"old format","source_refs":[],"request_id":"old"}`, `{"space_id":"private","record_kind":"note","basis":"reported","status":"active","statement":"missing evidence","request_id":"bad"}`} {
		if err := os.WriteFile(writePath, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		unopened := filepath.Join(dir, "must-stay-absent")
		var out, stderr bytes.Buffer
		if err := execute([]string{"--data", unopened, "memory", "write", "--file", writePath}, &out, &stderr); err == nil || out.Len() != 0 {
			t.Fatalf("invalid belief write: %v %q", err, out.String())
		}
		if _, err := os.Stat(unopened); !os.IsNotExist(err) {
			t.Fatalf("invalid belief write opened data: %v", err)
		}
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
	checkHistory(restored)
	if got := string(run(restored, "open", "--event", page.Results[0].Ref.EventID, "--raw")); got != line {
		t.Fatal("CLI restore changed source")
	}
}

func TestMalformedArgsDoNotCreateDataDirectory(t *testing.T) {
	for _, args := range [][]string{{"search", "--space", "x", "--query", "secret", "--limit", "-1"}, {"import", "--provider", "claude"}, {"delete", "--artifact", "x"}, {"memory", "write"}, {"index", "bad"}, {"mcp", "--stdio", "--agent", "agent/aluna"}, {"mcp", "--stdio", "--pin-budget=0"}, {"mcp", "--stdio", "--pin-budget=-1"}, {"mcp", "--stdio", "--turn-file="}, {"mcp", "--stdio", "--turn-file"}, {"mcp", "--stdio", "--areas=a,,b"}, {"mcp", "--stdio", "--areas=,"}} {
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
