package minerva_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

func TestPollStampOnlyKeepsClaudeCursor(t *testing.T) {
	file := transcript(t, message("first", "", "user", "birch"))
	s := open(t, t.TempDir())
	defer s.Close()
	var logs bytes.Buffer
	ctx := ownertrace.WithPollLogger(t.Context(), log.New(&logs, "", 0))
	poll := func() model.ImportReceipt {
		t.Helper()
		r, err := s.SyncOnceMode(ctx, owner, "claude", "mac", "s", file, model.SyncPoll)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := poll(); r.Created == 0 {
		t.Fatal("missing initial event")
	}
	touch := time.Unix(3000, 0)
	if err := os.Chtimes(file, touch, touch); err != nil {
		t.Fatal(err)
	}
	r := poll()
	if r.Status != "unchanged" || r.Files.Skipped != 0 || r.Files.Replayed != 0 || r.Files.JSONLBytes != 0 ||
		strings.Count(logs.String(), "poll stamp_only bytes=") != 1 || !strings.Contains(logs.String(), " match=true") {
		t.Fatalf("touched file: %+v, %s", r, &logs)
	}
	if r := poll(); r.Files.Skipped != 1 {
		t.Fatal("verified stamp not saved")
	}
	// Same-size edit under a fresh stamp must reach the existing event revision.
	if err := os.WriteFile(file, []byte(message("first", "", "user", "larch")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if r := poll(); r.Revised != 1 || r.Files.Replayed != 1 || !strings.Contains(logs.String(), " match=false") {
		t.Fatalf("modified file: %+v, %s", r, &logs)
	}
}

func TestPollAppendAfterUnconfirmedStamp(t *testing.T) {
	for _, mutation := range []string{"append", "rewrite-and-append"} {
		t.Run(mutation, func(t *testing.T) {
			first := message("a", "", "user", "birch")
			// An edit to the first message is outside the ordinary 64 KiB tail check.
			second := message("b", "a", "assistant", strings.Repeat("x", 70<<10))
			file := transcript(t, first, second)
			s := open(t, t.TempDir())
			poll := func(ctx context.Context) model.ImportReceipt {
				t.Helper()
				r, err := s.SyncOnceMode(ctx, owner, "claude", "mac", "s", file, model.SyncPoll)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			poll(t.Context())
			at := time.Unix(1000, 0)
			if err := os.Chtimes(file, at, at); err != nil {
				t.Fatal(err)
			}
			changed := false
			ctx := source.WithProgress(t.Context(), func(p source.Progress) {
				if changed || p.Phase != source.Capturing {
					return
				}
				changed = true
				if mutation == "rewrite-and-append" {
					first = strings.Replace(first, "birch", "larch", 1)
				}
				third := message("c", "b", "user", "cedar")
				if err := os.WriteFile(file, []byte(strings.Join([]string{first, second, third, ""}, "\n")), 0600); err != nil {
					t.Fatal(err)
				}
			})
			if r := poll(ctx); !changed || r.Files.JSONLBytes != 0 || r.Files.Replayed != 0 {
				t.Fatalf("racing poll: %+v", r)
			}
			r := poll(t.Context())
			if r.Created != 1 {
				t.Fatalf("lost appended message: %+v", r)
			}
			if mutation == "append" && (r.Files.Appended != 1 || r.Files.Replayed != 0 || r.Revised != 0) {
				t.Fatalf("unnecessary replay: %+v", r)
			}
			if mutation == "rewrite-and-append" && (r.Files.Replayed != 1 || r.Revised != 1) {
				t.Fatalf("missed edited prefix: %+v", r)
			}
			if r := poll(t.Context()); r.Files.Skipped != 1 {
				t.Fatal("stable stamp not committed")
			}
		})
	}
}

func TestSyncCursorMatchesFullImportAndKeepsOldOrdinals(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "history.jsonl")
			parts := []string{
				"{\"type\":\"session_meta\",\"payload\":{\"id\":\"main\",\"cwd\":\"/workspace/original\"}}\r\n\n",
				"{\"type\":\"response_item\",\"timestamp\":\"2026-01-01T00:00:00Z\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"cedar\"}}\n",
				"\n{\"type\":\"compacted\",\"payload\":{}}\n{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":\"pine\"}}\n",
			}
			if provider == "claude" {
				parts = []string{
					"{\"type\":\"user\",\"sessionId\":\"s\",\"uuid\":\"a\",\"cwd\":\"/old\",\"message\":{\"role\":\"user\",\"content\":\"cedar\"}}\n\n",
					"{\"type\":\"assistant\",\"sessionId\":\"s\",\"parentUuid\":\"a\",\"cwd\":\"/new\",\"message\":{\"role\":\"assistant\",\"content\":\"fir\"}}\n",
					"\n{\"type\":\"system\",\"subtype\":\"compact_boundary\",\"sessionId\":\"s\",\"uuid\":\"boundary\"}\n{\"type\":\"user\",\"sessionId\":\"s\",\"isCompactSummary\":true,\"parentUuid\":\"boundary\",\"message\":{\"role\":\"user\",\"content\":\"summary\"}}\n",
				}
			}
			root := t.TempDir()
			opts := model.SyncOptions{Mode: model.SyncPoll, MainSessionsOnly: true}
			for i, part := range parts {
				f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.WriteString(part); err != nil {
					t.Fatal(err)
				}
				if err = f.Close(); err != nil {
					t.Fatal(err)
				}
				s := open(t, root)
				r, err := s.SyncOnceWithOptions(context.Background(), owner, provider, "mac", "s", file, opts)
				s.Close()
				if err != nil || r.Created == 0 || r.Revised != 0 || r.Files.JSONLBytes != int64(len(part)) || i > 0 && r.Files.Appended != 1 {
					t.Fatalf("pass %d %+v %v", i, r, err)
				}
			}
			read := func(path string, query string) []string {
				t.Helper()
				db, err := sql.Open("sqlite", filepath.Join(path, "minerva.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				rows, err := db.Query(query)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var out []string
				for rows.Next() {
					var v string
					if err := rows.Scan(&v); err != nil {
						t.Fatal(err)
					}
					out = append(out, v)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				return out
			}
			oldBlobs, err := filepath.Glob(filepath.Join(root, "blobs", "*", "*"))
			if err != nil || len(oldBlobs) != 3 {
				t.Fatalf("raw segments %d %v", len(oldBlobs), err)
			}
			const logical = `SELECT json_array(e.id,e.current_revision,r.digest,hex(r.raw),o.ordinal,(select min(k.ordinal) from occurrences k where k.event_id=e.id))
 FROM events e join event_revisions r on r.event_id=e.id and r.revision=e.current_revision join session_event_order o on o.event_id=e.id ORDER BY e.id`
			segmentRefs := read(root, "SELECT locator FROM occurrences WHERE instr(locator,'#segment:')>0")
			if len(segmentRefs) == 0 {
				t.Fatal("missing segment-local provenance")
			}
			for _, loc := range segmentRefs {
				if !strings.Contains(loc, "history.jsonl#line:") {
					t.Fatalf("lost stable logical label %s", loc)
				}
			}
			const conversations = `SELECT json_array(id,title,external_id,parent_id,active_leaf_event_id,w.workspace) FROM conversations c LEFT JOIN conversation_workspace w ON w.conversation_id=c.id ORDER BY id`
			full := t.TempDir()
			s := open(t, full)
			if _, err = s.ImportPath(context.Background(), owner, provider, "mac", "s", file); err != nil {
				t.Fatal(err)
			}
			s.Close()
			for _, q := range []string{logical, conversations} {
				if !reflect.DeepEqual(read(root, q), read(full, q)) {
					t.Fatal("segment and full logical data differ", q)
				}
			}
			if err = os.Rename(file, file+".original"); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(file, []byte(strings.Join(parts, "")), 0600); err != nil {
				t.Fatal(err)
			}
			s = open(t, root)
			r, err := s.SyncOnceWithOptions(context.Background(), owner, provider, "mac", "s", file, opts)
			s.Close()
			if err != nil || r.Files.Replayed != 1 || r.Created+r.Revised != 0 || r.Unchanged == 0 {
				t.Fatalf("replacement replay %+v %v", r, err)
			}
			if !reflect.DeepEqual(read(root, logical), read(full, logical)) {
				t.Fatal("replay changed logical events or ordinal")
			}
		})
	}
}

func TestSyncCursorRecoversUnreadableParserState(t *testing.T) {
	root := t.TempDir()
	p := transcript(t, message("m", "", "user", "one"))
	s := open(t, root)
	if _, err := s.SyncOnce(context.Background(), owner, "claude", "mac", "s", p); err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE sync_jsonl_cursors SET cursor=CAST(json_set(cursor,'$.Position.state',json('{}')) AS BLOB)")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(message("n", "m", "assistant", "two") + "\n"); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, root)
	r, err := s.SyncOnce(context.Background(), owner, "claude", "mac", "s", p)
	if err != nil || r.Created != 1 || r.Revised != 0 || r.Unchanged != 1 || r.Files.Replayed != 1 {
		t.Fatalf("corrupt cursor recovery %+v %v", r, err)
	}
}

func TestSyncCursorDeletionDropsOnlyAffectedFile(t *testing.T) {
	root := t.TempDir()
	first := transcript(t, message("p", "", "user", "birch"))
	second := transcript(t, message("q", "", "user", "larch"))
	s := open(t, root)
	ctx := context.Background()
	for _, file := range []string{first, second} {
		if _, err := s.SyncOnce(ctx, owner, "claude", "mac", "s", file); err != nil {
			t.Fatal(err)
		}
	}
	hit := search(t, s, "s", "birch").Results[0]
	ev, err := s.OpenSource(ctx, owner, hit.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DeleteArtifact(ctx, owner, ev.ArtifactID); err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow("SELECT count(*) FROM sync_jsonl_cursors").Scan(&n); err != nil || n != 1 {
		t.Fatalf("surviving cursors %d %v", n, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM sync_jsonl_artifacts WHERE artifact_id=?", ev.ArtifactID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("deleted provenance %d %v", n, err)
	}
	// The caller still owns the original file. Appending to it after deletion
	// must admit the new line without retaining another copy of the erased one.
	f, err := os.OpenFile(first, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	row := message("new", "p", "assistant", "sequoia") + "\n"
	if _, err := f.WriteString(row); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, root)
	r, err := s.SyncOnceWithOptions(ctx, owner, "claude", "mac", "s", first, model.SyncOptions{Mode: model.SyncPoll, MainSessionsOnly: true})
	if err != nil || r.Created != 1 || r.Files.JSONLBytes != int64(len(row)) {
		t.Fatalf("after deletion %+v %v", r, err)
	}
	if hits := search(t, s, "s", "birch").Results; len(hits) != 0 {
		t.Fatal("erased event returned in search")
	}
	if _, err := s.OpenSource(ctx, owner, hit.Ref); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("erased reference: %v", err)
	}
	hits := search(t, s, "s", "sequoia").Results
	if len(hits) != 1 {
		t.Fatalf("new event hits: %d", len(hits))
	}
	newEvent, err := s.OpenSource(ctx, owner, hits[0].Ref)
	if err != nil || !strings.Contains(string(newEvent.Raw), "sequoia") {
		t.Fatalf("new event: %v", err)
	}
	blobs, err := filepath.Glob(filepath.Join(root, "blobs", "*", "*"))
	if err != nil || len(blobs) != 2 {
		t.Fatalf("managed artifacts %d: %v", len(blobs), err)
	}
	for _, file := range blobs {
		b, err := os.ReadFile(file)
		if err != nil || bytes.Contains(b, []byte("birch")) {
			t.Fatalf("erased bytes in managed artifacts or read error: %v", err)
		}
	}
	if err := db.QueryRow("SELECT count(*) FROM sync_jsonl_cursors").Scan(&n); err != nil || n != 1 {
		t.Fatalf("private cursor recreated after erasure: %d %v", n, err)
	}
	info, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	var end int64
	if err := db.QueryRow("SELECT end_offset FROM sync_jsonl_erased_prefix").Scan(&end); err != nil || end != info.Size() {
		t.Fatalf("recovery boundary %d, file length %d: %v", end, info.Size(), err)
	}

}

func TestSyncCodexContinuesAfterDeletingMiddleSegment(t *testing.T) {
	root, file := t.TempDir(), filepath.Join(t.TempDir(), "rollout.jsonl")
	ctx := context.Background()
	row := func(text string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"user","content":"` + text + `"}}` + "\n"
	}
	var content string
	for i, line := range []string{`{"type":"session_meta","payload":{"id":"stable","cwd":"/example"}}` + "\n" + row("cedar"), row("birch"), row("pine"), row("willow")} {
		content += line
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		s := open(t, root)
		r, err := s.SyncOnceWithOptions(ctx, owner, "codex", "mac", "s", file, model.SyncOptions{Mode: model.SyncPoll, MainSessionsOnly: true})
		if err != nil || r.Files.JSONLBytes != int64(len(line)) {
			t.Fatalf("pass %d: %+v %v", i, r, err)
		}
		if i == 1 {
			hit := search(t, s, "s", "birch").Results[0]
			e, err := s.OpenSource(ctx, owner, hit.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.DeleteArtifact(ctx, owner, e.ArtifactID); err != nil {
				t.Fatal(err)
			}
		}
		s.Close()
	}
	s := open(t, root)
	for _, word := range []string{"cedar", "pine", "willow"} {
		hits := search(t, s, "s", word).Results
		if len(hits) != 1 {
			t.Fatalf("missing %s: %d hits", word, len(hits))
		}
		e, err := s.OpenSource(ctx, owner, hits[0].Ref)
		if err != nil || !bytes.Contains(e.Raw, []byte(word)) {
			t.Fatalf("open %s: %v", word, err)
		}
		if word == "willow" && !strings.Contains(e.Locator, "rollout.jsonl#line:5#segment:") {
			t.Fatalf("lost original line: %s", e.Locator)
		}
	}
	if len(search(t, s, "s", "birch").Results) != 0 {
		t.Fatal("deleted middle segment returned")
	}
}

func TestSyncDeletedPrefixChangedDoesNotBlockOtherFiles(t *testing.T) {
	for _, change := range []string{"rewrite", "truncate", "replace"} {
		t.Run(change, func(t *testing.T) {
			root, tree := t.TempDir(), t.TempDir()
			file := filepath.Join(tree, "a.jsonl")
			original := message("erased", "", "user", "oldbirch") + "\n"
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(file, original)
			s := open(t, root)
			ctx := context.Background()
			opts := model.SyncOptions{Mode: model.SyncVerify, MainSessionsOnly: true}
			if _, err := s.SyncOnceWithOptions(ctx, owner, "claude", "mac", "s", tree, opts); err != nil {
				t.Fatal(err)
			}
			hit := search(t, s, "s", "oldbirch").Results[0]
			ev, err := s.OpenSource(ctx, owner, hit.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.DeleteArtifact(ctx, owner, ev.ArtifactID); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "truncate":
				write(file, original[:len(original)/2])
			case "rewrite":
				write(file, strings.Replace(original, "oldbirch", "badbirch", 1))
			case "replace":
				replacement := filepath.Join(tree, "replacement")
				write(replacement, strings.Replace(original, "oldbirch", "badbirch", 1))
				if err := os.Rename(replacement, file); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(tree, "b.jsonl"), message("other", "", "user", "willow")+"\n")
			r, err := s.SyncOnceWithOptions(ctx, owner, "claude", "mac", "s", tree, opts)
			if !errors.Is(err, model.ErrDeleted) || r.Status != "partial" || r.Files.DeletedPrefixChanged != 1 || r.Files.Failed != 1 || r.Created != 1 || len(search(t, s, "s", "willow").Results) != 1 {
				t.Fatalf("changed prefix: receipt %+v files %+v error %v", r, r.Files, err)
			}
			// Restoring the known prefix makes the same file recoverable.
			write(file, original+message("new", "erased", "assistant", "sequoia")+"\n")
			r, err = s.SyncOnceWithOptions(ctx, owner, "claude", "mac", "s", tree, opts)
			if err != nil || r.Created != 1 || r.Files.DeletedPrefixChanged != 0 || len(search(t, s, "s", "oldbirch").Results) != 0 {
				t.Fatalf("restored file: %+v %v", r, err)
			}
		})
	}
}

func TestSyncCursorIdenticalSegmentsHaveDistinctOccurrences(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(p, []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"s\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := open(t, t.TempDir())
	ctx := context.Background()
	sync := func() {
		t.Helper()
		if _, err := s.SyncOnceWithOptions(ctx, owner, "codex", "mac", "s", p, model.SyncOptions{Mode: model.SyncPoll, MainSessionsOnly: true}); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	row := "{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"silverbirch\"}}\n"
	for range 2 {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.WriteString(row); err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}
		sync()
	}
	hits := search(t, s, "s", "silverbirch").Results
	if len(hits) != 2 {
		t.Fatalf("expected two source lines, got %d", len(hits))
	}
	sum := sha256.Sum256([]byte(row))
	digest := hex.EncodeToString(sum[:])
	for _, hit := range hits {
		e, err := s.OpenSource(ctx, owner, hit.Ref)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: digest, Locator: e.Locator})
		if err != nil || ref != hit.Ref {
			t.Fatalf("ambiguous segment occurrence %v %v", ref, err)
		}
	}
}
