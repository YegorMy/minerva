package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"aluna/minerva/migrations"
	"aluna/minerva/model"
)

// buildV4Backup makes a non-empty v4 database with one live and one journal-named item and a real
// manifest produced by the unchanged backupLocked. It returns the backup dir and the journal path.
func buildV4Backup(t *testing.T, userVersion int) (backup, journal string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, m := range migrations.Ordered[:4] {
		if _, err = db.ExecContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"old", "gone"} {
		body, _ := json.Marshal(model.Memory{ID: id, SpaceID: "sp", Revision: 1, Kind: "note", Status: "active", Statement: id + " body", Author: "owner"})
		if _, err = db.Exec("INSERT INTO memory_items(id,space_id,current_revision) VALUES(?, 'sp',1)", id); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("INSERT INTO memory_revisions(item_id,revision,body) VALUES(?,1,?)", id, string(body)); err != nil {
			t.Fatal(err)
		}
	}
	w := model.MemoryWrite{SpaceID: "sp", Kind: "note", Status: "active", Statement: "old body", RequestID: "req-old"}
	if _, err = db.Exec("INSERT INTO write_requests(principal,request_id,digest,item_id,revision) VALUES('owner','req-old',?,'old',1)", legacyDigest(w)); err != nil {
		t.Fatal(err)
	}
	if userVersion != 4 {
		if _, err = db.Exec("PRAGMA user_version=" + string(rune('0'+userVersion/10)) + string(rune('0'+userVersion%10))); err != nil {
			t.Fatal(err)
		}
	}
	jb, _ := json.Marshal(deletionEntry{ArtifactID: "art-x", Artifacts: []string{"art-x"}, SpaceID: "sp", Memories: []string{"gone"}, Principal: "owner"})
	journal = filepath.Join(root, "deletions.jsonl")
	if err = os.WriteFile(journal, append(jb, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	backup = filepath.Join(t.TempDir(), "backup")
	if err = backupLocked(ctx, &Store{db: db, root: root}, backup); err != nil {
		t.Fatal(err)
	}
	m, err := readManifest(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err = verifyManifest(ctx, backup, m); err != nil {
		t.Fatal(err)
	}
	return backup, journal
}

func TestRestoreV4BackupMigratesAndAppliesJournal(t *testing.T) {
	ctx := context.Background()
	backup, journal := buildV4Backup(t, 4)
	restored := filepath.Join(t.TempDir(), "restored")
	if err := Restore(ctx, backup, restored, journal); err != nil {
		t.Fatalf("valid v4 backup must restore: %v", err)
	}
	var wm [3]int64
	for round := 0; round < 2; round++ {
		s := openRoot(t, restored)
		var v int
		if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != migrations.Version {
			t.Fatalf("round %d version %d %v", round, v, err)
		}
		h, err := s.MemoryHistory(ctx, owner, "old")
		if err != nil || len(h) != 1 || h[0].Statement != "old body" {
			t.Fatalf("round %d history %+v %v", round, h, err)
		}
		replay, err := s.WriteMemory(ctx, owner, model.MemoryWrite{SpaceID: "sp", Kind: "note", Status: "active", Statement: "old body", RequestID: "req-old"})
		if err != nil || !reflect.DeepEqual(replay, h[0]) {
			t.Fatalf("round %d replay %+v %v", round, replay, err)
		}
		if _, err = s.MemoryHistory(ctx, owner, "gone"); !errors.Is(err, model.ErrDeleted) {
			t.Fatalf("round %d journal not applied: %v", round, err)
		}
		var body string
		if err = s.db.QueryRow("SELECT r.body FROM belief_revisions r WHERE belief_id='gone'").Scan(&body); err != nil || body != "{}" {
			t.Fatalf("round %d body %q %v", round, body, err)
		}
		w := allWatermarks(t, s)
		if round == 0 {
			wm = w
		} else if w != wm {
			t.Fatalf("watermarks moved on reopen: %v -> %v", wm, w)
		}
		s.Close()
	}
}

func TestRestoreRefusesUnsupportedVersionAndLeavesNothing(t *testing.T) {
	ctx := context.Background()
	backup, journal := buildV4Backup(t, 99)
	parent := t.TempDir()
	dest := filepath.Join(parent, "restored")
	if err := Restore(ctx, backup, dest, journal); err == nil || !strings.Contains(err.Error(), "unsupported schema version 99") {
		t.Fatalf("future version accepted: %v", err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("destination created: %v", err)
	}
	if ents, _ := os.ReadDir(parent); len(ents) != 0 {
		t.Fatalf("restore left residue: %v", ents)
	}
}

func TestWriteMemoryFirstResponseEqualsReplay(t *testing.T) {
	ctx := context.Background()
	for name, refs := range map[string][]model.SourceRef{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			s := openRoot(t, t.TempDir())
			defer s.Close()
			w := model.MemoryWrite{SpaceID: "sp", Kind: "note", Status: "active", Statement: "no evidence", Refs: refs, RequestID: "r-" + name}
			first, err := s.WriteMemory(ctx, owner, w)
			if err != nil {
				t.Fatal(err)
			}
			replay, err := s.WriteMemory(ctx, owner, w)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(first, replay) || first.Refs != nil {
				t.Fatalf("first %+v replay %+v", first, replay)
			}
			a, _ := json.Marshal(first)
			b, _ := json.Marshal(replay)
			if string(a) != string(b) {
				t.Fatalf("json differs: %s vs %s", a, b)
			}
			// The legacy digest of the input still distinguishes [] from nil.
			if legacyDigest(model.MemoryWrite{Refs: []model.SourceRef{}}) == legacyDigest(model.MemoryWrite{}) {
				t.Fatal("legacy digest changed")
			}
		})
	}
}
