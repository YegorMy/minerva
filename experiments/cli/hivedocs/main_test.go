package hivedocs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func shaOf(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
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
	review := filepath.Join(ws, "STATE.md")
	ticketMd := filepath.Join(ws, "tickets/TICKET-aaaa1111/TICKET.md")
	// PRD: a Write wrote exactly these bytes. STATE and TICKET: write events exist, but none wrote
	// the current bytes (their first_write is a hint, never the event time).
	b, _ := json.Marshal(map[string]writeEntry{
		prd:      {FirstWrite: "2020-01-01T00:00:00Z", Session: "synthetic-session", WriteSHAs: map[string]string{shaOf(t, prd): stamp}},
		review:   {FirstWrite: stamp, LastWrite: stamp, Session: "synthetic-session", WriteSHAs: map[string]string{strings.Repeat("0", 64): stamp}},
		ticketMd: {FirstWrite: stamp, Session: "synthetic-session"},
	})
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
	if got := sum.Total.DateSources; got["write_event_exact"] != 1 || got["frontmatter_day"] != 1 || got["not_after_file_mtime"] != 3 {
		t.Fatalf("date sources: %v", got)
	}
	if sum.Total.WriteEventsUnmatched != 2 {
		t.Fatalf("write events unmatched: %d", sum.Total.WriteEventsUnmatched)
	}
	if strings.Contains(out.String(), "body synthetic") {
		t.Fatal("dry-run output must not contain document text")
	}

	docs, _, err := collect([]string{ws}, nil, map[string]writeEntry{prd: {FirstWrite: stamp}}) // first_write alone proves nothing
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
	if ticket.DateSource != "frontmatter_day" || ticket.Day != "2026-11-12" || ticket.Occurred != nil {
		t.Fatalf("ticket date: %+v", ticket)
	}
	for _, d := range docs {
		if strings.HasSuffix(d.Rel, "PRD.md") && (d.DateSource != "not_after_file_mtime" || d.Occurred != nil) {
			t.Fatalf("a first_write without a matching content sha must not date the document: %+v", d)
		}
	}
	_ = proj
}

func TestImportIdempotentAndMetadata(t *testing.T) {
	proj, ws, rootsFile := fixture(t)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	prd := filepath.Join(ws, "features/FEAT-1/PRD.md")
	idx := filepath.Join(t.TempDir(), "idx.json")
	early := stamp.Add(-time.Hour)
	b, _ := json.Marshal(map[string]writeEntry{prd: {FirstWrite: early.Format(time.RFC3339Nano), LastWrite: stamp.Format(time.RFC3339Nano), Session: "synthetic-session",
		WriteSHAs: map[string]string{shaOf(t, prd): stamp.Format(time.RFC3339Nano)}}})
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
	manifest, status, err := repo.ReadManifest(ctx, owner, "sp", conv.ID)
	if err != nil || status != model.ReadOK || len(manifest.Path) != 2 || len(manifest.Parts) != 2 {
		t.Fatalf("document path status=%s events=%d parts=%d err=%v", status, len(manifest.Path), len(manifest.Parts), err)
	}
	ev, err := repo.OpenEvent(ctx, owner, model.SourceRef{EventID: app.EventID("sp", "hivedocs", "hivedocs", prd, "s0000"), Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != "document" || ev.Role != "other" || ev.OccurredAt == nil || !ev.OccurredAt.Equal(stamp) || ev.Parts[0].Text != "preamble synthetic\n" {
		t.Fatalf("event: %+v", ev)
	}
	if st := ev.SourceTime; st == nil || st.Precision != "instant" || st.Source != "write_event" || model.CheckEventTime(ev.OccurredAt, st) != nil {
		t.Fatalf("write_event source time: %+v", st)
	}
	var praw eventRaw
	if json.Unmarshal(ev.Raw, &praw) != nil || praw.DateSource != "write_event_exact" || praw.HintFirstWrite == "" || praw.HintFileMtime == "" {
		t.Fatalf("prd raw: %+v", praw)
	}
	// every section shares the document source time
	ev2, err := repo.OpenEvent(ctx, owner, model.SourceRef{EventID: app.EventID("sp", "hivedocs", "hivedocs", prd, "s0001"), Revision: 1})
	if err != nil || ev2.SourceTime == nil || *ev2.SourceTime != *ev.SourceTime || !ev2.OccurredAt.Equal(stamp) {
		t.Fatalf("section 2: %+v %v", ev2, err)
	}
	ticket := filepath.Join(ws, "tickets/TICKET-aaaa1111/TICKET.md")
	ev, err = repo.OpenEvent(ctx, owner, model.SourceRef{EventID: app.EventID("sp", "hivedocs", "hivedocs", ticket, "s0000"), Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	var raw eventRaw
	if json.Unmarshal(ev.Raw, &raw) != nil || ev.OccurredAt != nil || raw.DateSource != "frontmatter_day" || raw.DatePrec != "day" ||
		ev.SourceTime == nil || *ev.SourceTime != (model.SourceTime{At: "2026-11-12", Precision: "day", Source: "frontmatter_created"}) ||
		raw.Date != "2026-11-12" || raw.Frontmatter["status"] != "open" || !strings.HasPrefix(ev.Parts[0].Text, "---\nid:") {
		t.Fatalf("ticket event: %+v raw=%+v", ev, raw)
	}
}

func TestHelpAndBadArgs(t *testing.T) {
	for _, a := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := run([]string{a}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), "Usage:") || !strings.Contains(out.String(), "--repair-paths") {
			t.Fatalf("%s: %v", a, err)
		}
	}
	var h bytes.Buffer
	_ = run([]string{"--help"}, &h, &bytes.Buffer{})
	if !strings.Contains(h.String(), "--exclude FILE") {
		t.Fatal("help must document --exclude")
	}
	if run([]string{"--bogus"}, &bytes.Buffer{}, &bytes.Buffer{}) == nil || run(nil, &bytes.Buffer{}, &bytes.Buffer{}) == nil {
		t.Fatal("bad invocations must fail")
	}
}

func dryWithExclude(t *testing.T, ws, excl string) (summary, error) {
	t.Helper()
	rootsFile := filepath.Join(t.TempDir(), "roots.txt")
	write(t, rootsFile, ws+"\n")
	exFile := filepath.Join(t.TempDir(), "exclude.txt")
	write(t, exFile, "# eval sets\n\n"+excl+"\n")
	var out bytes.Buffer
	var sum summary
	if err := run([]string{"--roots", rootsFile, "--exclude", exFile, "--dry-run"}, &out, &bytes.Buffer{}); err != nil {
		return sum, err
	}
	return sum, json.Unmarshal(out.Bytes(), &sum)
}

func TestExcludeSkipsAndCounts(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	write(t, filepath.Join(ws, "g3/q/NOTES.md"), "synthetic one")
	write(t, filepath.Join(ws, "keep/NOTES.md"), "synthetic two")
	sum, err := dryWithExclude(t, ws, filepath.Join(ws, "g3"))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total.Files != 1 || sum.Skipped["excluded"] != 1 {
		t.Fatalf("files=%d skipped=%v", sum.Total.Files, sum.Skipped)
	}
}

func TestExcludeDirectoryBoundary(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	write(t, filepath.Join(ws, "g3/NOTES.md"), "synthetic one")
	write(t, filepath.Join(ws, "g3x/NOTES.md"), "synthetic two")
	sum, err := dryWithExclude(t, ws, filepath.Join(ws, "g3"))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total.Files != 1 || sum.Skipped["excluded"] != 1 {
		t.Fatalf("g3x must be kept: files=%d skipped=%v", sum.Total.Files, sum.Skipped)
	}
}

func TestExcludeRelativePathIsError(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	write(t, filepath.Join(ws, "a/NOTES.md"), "synthetic")
	if _, err := dryWithExclude(t, ws, "g3"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("want absolute-path error, got %v", err)
	}
}
