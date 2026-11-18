package minerva_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"aluna/minerva/model"
)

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
