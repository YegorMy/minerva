package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/migrations"
	"aluna/minerva/model"
)

// v4Fixture is a non-empty version-4 database built only from migrations 001-004.
type v4Fixture struct {
	root      string
	histories map[string][]model.Memory // what v4 returned, decoded from the stored bodies
	reqWrite  model.MemoryWrite         // the write recorded under owner/req-1
}

func legacyDigest(w model.MemoryWrite) string {
	b, _ := json.Marshal(w)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func buildV4Fixture(t *testing.T) *v4Fixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, m := range migrations.Ordered[:4] {
		if _, err := db.ExecContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	f := &v4Fixture{root: root, histories: map[string][]model.Memory{}}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES('art-live','sp','d',0,'` + hexSHA("s") + `/` + hexSHA("b1") + `'),('art-gone','sp','d2',0,'` + hexSHA("s") + `/` + hexSHA("b2") + `')`)
	exec(`INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('conv','sp','','','','','')`)
	exec(`INSERT INTO events(id,conversation_id,current_revision) VALUES('ev-live','conv',1)`)
	exec(`INSERT INTO events(id,conversation_id,current_revision,deleted) VALUES('ev-gone','conv',1,1)`)
	exec(`INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES('ev-live',1,'art-live','d','{}',X'','[]')`)
	for i := 2; i <= 70; i++ { // the "big" item below references ev-live@1..70: every exact revision is real
		exec(`INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES('ev-live',?,'art-live','d','{}',X'','[]')`, i)
	}
	exec(`INSERT INTO tombstones(kind,id,space_id) VALUES('artifact','art-gone','sp'),('event','ev-gone','sp')`)
	exec(`UPDATE artifacts SET deleted=1 WHERE id='art-gone'`)

	ts := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	addRev := func(m model.Memory) {
		t.Helper()
		b, _ := json.Marshal(m)
		exec(`INSERT INTO memory_revisions(item_id,revision,body) VALUES(?,?,?)`, m.ID, m.Revision, string(b))
		for _, r := range m.Refs {
			exec(`INSERT OR IGNORE INTO memory_refs(item_id,item_revision,event_id,event_revision) VALUES(?,?,?,?)`, m.ID, m.Revision, r.EventID, r.Revision)
		}
		f.histories[m.ID] = append(f.histories[m.ID], m)
	}
	live := []model.SourceRef{{EventID: "ev-live", Revision: 1}}
	exec(`INSERT INTO memory_items(id,space_id,current_revision) VALUES('m1','sp',3)`)
	addRev(model.Memory{ID: "m1", SpaceID: "sp", Revision: 1, Kind: "fact", Status: "candidate", Statement: "first é世", Refs: live, Author: "owner", Reason: "r1", RecordedAt: ts})
	addRev(model.Memory{ID: "m1", SpaceID: "sp", Revision: 2, Kind: "fact", Status: "active", Statement: "second", Refs: nil, Author: "owner", RecordedAt: ts.Add(time.Hour)})
	addRev(model.Memory{ID: "m1", SpaceID: "sp", Revision: 3, Kind: "fact", Status: "disputed", Statement: "third", Refs: live, Author: "other", RecordedAt: ts.Add(2 * time.Hour)})
	f.reqWrite = model.MemoryWrite{SpaceID: "sp", Kind: "fact", Status: "candidate", Statement: "first é世", Refs: live, Reason: "r1", RequestID: "req-1"}
	exec(`INSERT INTO write_requests(principal,request_id,digest,item_id,revision) VALUES('owner','req-1',?,'m1',1)`, legacyDigest(f.reqWrite))

	// Beyond the new limits: 100 KiB statement, 70 evidence refs, a non-catalogue Kind.
	var refs []model.SourceRef
	for i := 1; i <= 70; i++ {
		refs = append(refs, model.SourceRef{EventID: "ev-live", Revision: int64(i)})
	}
	exec(`INSERT INTO memory_items(id,space_id,current_revision) VALUES('big','sp',1)`)
	addRev(model.Memory{ID: "big", SpaceID: "sp", Revision: 1, Kind: "weird-kind/ü", Status: "archived", Statement: strings.Repeat("x", 100<<10), Refs: refs, Author: "owner", RecordedAt: ts})

	// Quarantined item: erased body, refs still recorded.
	exec(`INSERT INTO memory_items(id,space_id,current_revision,quarantined) VALUES('mq','sp',1,1)`)
	exec(`INSERT INTO memory_revisions(item_id,revision,body) VALUES('mq',1,'{}')`)
	exec(`INSERT INTO memory_refs(item_id,item_revision,event_id,event_revision) VALUES('mq',1,'ev-gone',1)`)
	// Item named by the journal but not yet quarantined (crash between journal and apply).
	exec(`INSERT INTO memory_items(id,space_id,current_revision) VALUES('mj','sp',1)`)
	addRev(model.Memory{ID: "mj", SpaceID: "sp", Revision: 1, Kind: "note", Status: "active", Statement: "secret", Refs: []model.SourceRef{{EventID: "ev-gone", Revision: 1}}, Author: "owner", RecordedAt: ts})

	entry := deletionEntry{ArtifactID: "art-gone", Artifacts: []string{"art-gone"}, SpaceID: "sp", Events: []string{"ev-gone"}, Memories: []string{"mq", "mj"}, Principal: "owner"}
	jb, _ := json.Marshal(entry)
	if err := os.WriteFile(filepath.Join(root, "deletions.jsonl"), append(jb, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 4 {
		t.Fatalf("fixture version %d %v", v, err)
	}
	return f
}

func openRoot(t *testing.T, root string) *Store {
	t.Helper()
	b, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), root, b)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func allWatermarks(t *testing.T, s *Store) [3]int64 {
	t.Helper()
	var w [3]int64
	err := s.db.QueryRow(`SELECT (SELECT value FROM watermarks WHERE name='corpus'),(SELECT value FROM watermarks WHERE name='control'),(SELECT value FROM watermarks WHERE name='memory')`).Scan(&w[0], &w[1], &w[2])
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestMigrationV4FixtureToV5(t *testing.T) {
	ctx := context.Background()
	fx := buildV4Fixture(t)
	var wm [3]int64
	for round := 0; round < 3; round++ {
		s := openRoot(t, fx.root)
		var v, old int
		if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != migrations.Version {
			t.Fatalf("round %d version=%d %v", round, v, err)
		}
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('memory_items','memory_revisions','memory_refs','write_requests')`).Scan(&old); err != nil || old != 0 {
			t.Fatalf("old tables remain: %d %v", old, err)
		}
		for _, id := range []string{"m1", "big"} {
			h, err := s.MemoryHistory(ctx, owner, id)
			if err != nil {
				t.Fatalf("round %d %s: %v", round, id, err)
			}
			if !reflect.DeepEqual(h, fx.histories[id]) {
				t.Fatalf("round %d history of %s differs:\n got %+v\nwant %+v", round, id, h, fx.histories[id])
			}
		}
		// Legacy storage shape.
		var legacy, rev int
		var basis, attr, kind string
		if err := s.db.QueryRow(`SELECT b.legacy,r.basis,r.attribution,r.record_kind FROM beliefs b JOIN belief_revisions r ON r.belief_id=b.id WHERE b.id='big'`).Scan(&legacy, &basis, &attr, &kind); err != nil || legacy != 1 || basis != "unclassified" || attr != "unknown" || kind != "weird-kind/ü" {
			t.Fatalf("legacy shape %d %s %s %q %v", legacy, basis, attr, kind, err)
		}
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM belief_evidence WHERE belief_id='big' AND part_index IS NULL AND utf8_start IS NULL AND utf8_end IS NULL`).Scan(&n); err != nil || n != 70 {
			t.Fatalf("evidence rows %d %v", n, err)
		}
		_ = rev
		// Replay of the old request id: same exact revision; a different payload conflicts.
		got, err := s.WriteMemory(ctx, owner, fx.reqWrite)
		if err != nil || !reflect.DeepEqual(got, fx.histories["m1"][0]) {
			t.Fatalf("round %d replay: %+v %v", round, got, err)
		}
		changed := fx.reqWrite
		changed.Statement = "different"
		if _, err := s.WriteMemory(ctx, owner, changed); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("round %d conflict: %v", round, err)
		}
		var scheme string
		if err := s.db.QueryRow(`SELECT scheme FROM request_receipts WHERE principal='owner' AND request_id='req-1'`).Scan(&scheme); err != nil || scheme != model.DigestLegacyMemoryV1 {
			t.Fatalf("scheme %q %v", scheme, err)
		}
		// Deleted stays unavailable; the journal-named item was quarantined on replay and erased.
		for _, id := range []string{"mq", "mj"} {
			if _, err := s.MemoryHistory(ctx, owner, id); !errors.Is(err, model.ErrDeleted) {
				t.Fatalf("round %d %s: %v", round, id, err)
			}
			var q int
			var body string
			if err := s.db.QueryRow(`SELECT b.quarantined,r.body FROM beliefs b JOIN belief_revisions r ON r.belief_id=b.id WHERE b.id=?`, id).Scan(&q, &body); err != nil || q != 1 || body != "{}" {
				t.Fatalf("%s: q=%d body=%q %v", id, q, body, err)
			}
		}
		// Quarantined item keeps its id, revision and evidence rows.
		if err := s.db.QueryRow(`SELECT count(*) FROM belief_evidence WHERE belief_id='mq' AND revision=1 AND event_id='ev-gone'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("mq evidence %d %v", n, err)
		}
		// Export emits belief_revision records, never the quarantined ones.
		dst := filepath.Join(t.TempDir(), "x.jsonl")
		if err := s.Export(ctx, owner, "sp", dst); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(dst)
		if !strings.Contains(string(data), `"type":"belief_revision"`) || strings.Contains(string(data), `"memory_revision"`) || strings.Contains(string(data), "secret") || !strings.Contains(string(data), `"version":3`) {
			t.Fatalf("export shape: %.300s", data)
		}
		// Replay of an already-applied journal must not move watermarks again.
		w := allWatermarks(t, s)
		if round == 0 {
			wm = w
			if w[2] != 1 {
				t.Fatalf("memory watermark after journal apply: %v", w)
			}
		} else if w != wm {
			t.Fatalf("round %d watermarks moved: %v -> %v", round, wm, w)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.root, "deletions.jsonl")); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationFailureLeavesV4Intact(t *testing.T) {
	ctx := context.Background()
	for _, stage := range []string{"before_drop", "after_drop"} {
		t.Run(stage, func(t *testing.T) {
			fx := buildV4Fixture(t)
			migrationFault = func(s string) error {
				if s == stage {
					return fmt.Errorf("injected %s", s)
				}
				return nil
			}
			b, _ := blobfs.New(filepath.Join(fx.root, "blobs"))
			_, err := Open(ctx, fx.root, b)
			migrationFault = nil
			if err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("expected injected failure, got %v", err)
			}
			db, err := sql.Open("sqlite", filepath.Join(fx.root, "minerva.db"))
			if err != nil {
				t.Fatal(err)
			}
			var v, items, revs, refs, reqs, beliefs int
			db.QueryRow("PRAGMA user_version").Scan(&v)
			db.QueryRow("SELECT count(*) FROM memory_items").Scan(&items)
			db.QueryRow("SELECT count(*) FROM memory_revisions").Scan(&revs)
			db.QueryRow("SELECT count(*) FROM memory_refs").Scan(&refs)
			db.QueryRow("SELECT count(*) FROM write_requests").Scan(&reqs)
			db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name IN ('beliefs','request_receipts')").Scan(&beliefs)
			db.Close()
			if v != 4 || items != 4 || revs != 6 || refs != 74 || reqs != 1 || beliefs != 0 {
				t.Fatalf("not v4-intact: v=%d items=%d revs=%d refs=%d reqs=%d new=%d", v, items, revs, refs, reqs, beliefs)
			}
			// A later clean open completes the migration.
			s := openRoot(t, fx.root)
			defer s.Close()
			if h, err := s.MemoryHistory(ctx, owner, "m1"); err != nil || len(h) != 3 {
				t.Fatalf("after retry: %v %v", h, err)
			}
		})
	}
}

func TestV5DeleteReopenKeepsWatermarks(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"hello"}})
	m, err := f.s.WriteMemory(f.ctx, owner, model.MemoryWrite{SpaceID: "a", Kind: "note", Status: "active", Statement: "derived", Refs: []model.SourceRef{{EventID: "a/e1", Revision: 1}}, RequestID: "r"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.s.DeleteArtifact(f.ctx, owner, "art1")
	if err != nil || r.Memories != 1 {
		t.Fatalf("receipt %+v %v", r, err)
	}
	if _, err := f.s.MemoryHistory(f.ctx, owner, m.ID); !errors.Is(err, model.ErrDeleted) {
		t.Fatal(err)
	}
	want := allWatermarks(t, f.s)
	if want[1] != 1 || want[2] != 2 {
		t.Fatalf("control/memory after delete: %v", want)
	}
	for i := 0; i < 2; i++ {
		f.reopen()
		if got := allWatermarks(t, f.s); got != want {
			t.Fatalf("reopen %d moved watermarks: %v -> %v", i, want, got)
		}
		if _, err := f.s.MemoryHistory(f.ctx, owner, m.ID); !errors.Is(err, model.ErrDeleted) {
			t.Fatal(err)
		}
	}
}
