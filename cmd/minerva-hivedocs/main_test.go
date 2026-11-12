package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aluna/minerva/internal/app"
	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fixture builds a synthetic project with a .hive-workspace; all text is marked synthetic.
func fixture(t *testing.T) (proj, ws, rootsFile string) {
	proj = filepath.Join(t.TempDir(), "synthetic-proj")
	ws = filepath.Join(proj, ".hive-workspace")
	write(t, filepath.Join(proj, ".git", "HEAD"), "ref: x\n")
	write(t, filepath.Join(ws, "tickets/TICKET-aaaa1111/TICKET.md"),
		"---\nid: TICKET-aaaa1111\ntitle: \"Synthetic ticket\"\nstatus: open\ncreated: 2026-11-12\n---\n# Synthetic ticket\nintro synthetic\n## Goal\ngoal text synthetic\n```\n# not a heading\n```\n## Notes\nnotes synthetic\n")
	write(t, filepath.Join(ws, "tickets/TICKET-aaaa1111/REVIEW.md"), "# Review\nsynthetic review without frontmatter\n")
	write(t, filepath.Join(ws, "features/FEAT-1/PRD.md"), "preamble synthetic\n# PRD\nbody synthetic\n")
	write(t, filepath.Join(ws, "features/FEAT-1/README.md"), "# readme not an agent doc synthetic\n")
	write(t, filepath.Join(ws, "features/FEAT-1/repo/go.mod"), "module x\n")
	write(t, filepath.Join(ws, "features/FEAT-1/repo/PLAN.md"), "# inside repo synthetic\n")
	write(t, filepath.Join(ws, "features/FEAT-1/node_modules/PLAN.md"), "# junk synthetic\n")
	write(t, filepath.Join(ws, "notes/api-token-notes.md"), "# secret-like name synthetic\n")
	write(t, filepath.Join(ws, "notes/copy.md"), "# Review\nsynthetic review without frontmatter\n") // duplicate of REVIEW.md content
	write(t, filepath.Join(ws, "notes/review-context-x.md"), "# mechanical synthetic\n")
	write(t, filepath.Join(ws, "tickets/TICKET-aaaa1111/.review-worktree/REVIEW.md"), "# hidden synthetic\n")
	write(t, filepath.Join(ws, "STATE.md"), "# State\nsynthetic state\n")
	write(t, filepath.Join(ws, "config.yaml"), "kind: synthetic\n")
	write(t, filepath.Join(ws, "tickets/TICKET-aaaa1111/data.json"), "{}")
	rootsFile = filepath.Join(t.TempDir(), "roots.txt")
	write(t, rootsFile, ws+"\n")
	return
}

func TestSelectionSectionsDatesDryRun(t *testing.T) {
	proj, ws, rootsFile := fixture(t)
	stamp := time.Now().UTC().Format(time.RFC3339Nano) // real time of writing, synthetic marker is in the fixture text
	idx := filepath.Join(t.TempDir(), "idx.json")
	prd := filepath.Join(ws, "features/FEAT-1/PRD.md")
	b, _ := json.Marshal(map[string]writeEntry{prd: {FirstWrite: stamp, Session: "synthetic-session"}})
	write(t, idx, string(b))

	var out, errOut bytes.Buffer
	data := filepath.Join(t.TempDir(), "never")
	if err := run([]string{"--roots", rootsFile, "--write-index", idx, "--data", data, "--space", "sp", "--dry-run"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(data); err == nil {
		t.Fatal("dry-run created a store")
	}
	var sum summary
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	// TICKET.md, REVIEW.md, PRD.md, STATE.md, config.yaml selected (5); copy.md is a duplicate.
	if sum.Total.Files != 5 || sum.Duplicates.Files != 1 {
		t.Fatalf("selection: %+v dup=%+v", sum.Total, sum.Duplicates)
	}
	for reason, n := range map[string]int{"hidden_dir": 1, "junk_dir": 1, "repo_subtree": 1, "secret_like_name": 1, "mechanical": 1, "features_non_doc": 1} {
		if sum.Skipped[reason] != n {
			t.Fatalf("skipped[%s]=%d want %d (%v)", reason, sum.Skipped[reason], n, sum.Skipped)
		}
	}
	if got := sum.Total.DateSources; got["write_index"] != 1 || got["frontmatter_created"] != 1 || got["file_mtime"] != 3 {
		t.Fatalf("date sources: %v", got)
	}
	if strings.Contains(out.String(), "body synthetic") {
		t.Fatal("dry-run output must not contain document text")
	}

	docs, _, err := collect([]string{ws}, map[string]writeEntry{prd: {FirstWrite: stamp}})
	if err != nil {
		t.Fatal(err)
	}
	var ticket *docInfo
	for _, d := range docs {
		if strings.HasSuffix(d.Rel, "TICKET.md") {
			ticket = d
		}
	}
	text, _ := os.ReadFile(ticket.Abs)
	secs := sections(string(text), true)
	var heads []string
	rebuilt := ""
	for _, s := range secs {
		heads = append(heads, s.path)
		rebuilt += string(text)[s.start:s.end]
	}
	if strings.Join(heads, "|") != "|Synthetic ticket|Synthetic ticket > Goal|Synthetic ticket > Notes" || rebuilt != string(text) {
		t.Fatalf("sections %q tile=%v", heads, rebuilt == string(text))
	}
	if ticket.DateSource != "frontmatter_created" || ticket.Day != "2026-11-12" || ticket.Occurred != nil {
		t.Fatalf("ticket date: %+v", ticket)
	}
	_ = proj
}

func TestImportIdempotentAndMetadata(t *testing.T) {
	proj, ws, rootsFile := fixture(t)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	prd := filepath.Join(ws, "features/FEAT-1/PRD.md")
	idx := filepath.Join(t.TempDir(), "idx.json")
	b, _ := json.Marshal(map[string]writeEntry{prd: {FirstWrite: stamp.Format(time.RFC3339Nano), Session: "synthetic-session"}})
	write(t, idx, string(b))
	data := filepath.Join(t.TempDir(), "store")

	args := []string{"--roots", rootsFile, "--write-index", idx, "--data", data, "--space", "sp"}
	counts := func() (created, revised int) {
		var out bytes.Buffer
		if err := run(args, &out, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		var r struct{ Receipt model.ImportReceipt }
		if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.Receipt.Status != "completed" {
			t.Fatalf("%v %s", err, out.String())
		}
		return r.Receipt.Created, r.Receipt.Revised
	}
	if c, _ := counts(); c == 0 {
		t.Fatal("first import created nothing")
	}
	if c, r := counts(); c != 0 || r != 0 {
		t.Fatalf("reimport created=%d revised=%d", c, r)
	}

	ctx := context.Background()
	blobs, err := blobfs.New(filepath.Join(data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(ctx, data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	owner := model.Auth{Principal: "t", Owner: true}
	conv, err := repo.OpenConversation(ctx, owner, app.ConversationID("sp", "hivedocs", "hivedocs", prd))
	if err != nil {
		t.Fatal(err)
	}
	want := model.Workspace{CWD: filepath.Dir(prd), RepoRoot: proj, Repo: "synthetic-proj", RelPath: ".hive-workspace/features/FEAT-1"}
	if conv.Workspace == nil || *conv.Workspace != want || conv.Title != "features/FEAT-1/PRD.md" {
		t.Fatalf("conversation: %+v", conv)
	}
	ev, err := repo.OpenEvent(ctx, owner, model.SourceRef{EventID: app.EventID("sp", "hivedocs", "hivedocs", prd, "s0000"), Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != "document" || ev.Role != "other" || ev.OccurredAt == nil || !ev.OccurredAt.Equal(stamp) || ev.Parts[0].Text != "preamble synthetic\n" {
		t.Fatalf("event: %+v", ev)
	}
	ticket := filepath.Join(ws, "tickets/TICKET-aaaa1111/TICKET.md")
	ev, err = repo.OpenEvent(ctx, owner, model.SourceRef{EventID: app.EventID("sp", "hivedocs", "hivedocs", ticket, "s0000"), Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	var raw eventRaw
	if json.Unmarshal(ev.Raw, &raw) != nil || ev.OccurredAt != nil || raw.DateSource != "frontmatter_created" || raw.DatePrec != "day" ||
		raw.Date != "2026-11-12" || raw.Frontmatter["status"] != "open" || !strings.HasPrefix(ev.Parts[0].Text, "---\nid:") {
		t.Fatalf("ticket event: %+v raw=%+v", ev, raw)
	}
}

func TestHelpAndBadArgs(t *testing.T) {
	for _, a := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := run([]string{a}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), "Usage:") {
			t.Fatalf("%s: %v", a, err)
		}
	}
	if run([]string{"--bogus"}, &bytes.Buffer{}, &bytes.Buffer{}) == nil || run(nil, &bytes.Buffer{}, &bytes.Buffer{}) == nil {
		t.Fatal("bad invocations must fail")
	}
}
