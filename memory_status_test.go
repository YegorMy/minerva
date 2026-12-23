package minerva_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

func TestMemoryStatusCodexAndOpenCodeImports(t *testing.T) {
	root := t.TempDir()
	codexFile := filepath.Join(root, "rollout.jsonl")
	if err := os.WriteFile(codexFile, []byte(`{"type":"session_meta","payload":{"id":"s"}}
{"type":"compacted","id":"marker","payload":{"message":"synthetic"}}
{"type":"response_item","id":"after","payload":{"type":"message","role":"user","content":"continue"}}
`), 0600); err != nil {
		t.Fatal(err)
	}
	openCodeFile := filepath.Join(root, "opencode.db")
	db, err := sql.Open("sqlite", openCodeFile)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE session(id TEXT PRIMARY KEY,parent_id TEXT,title TEXT,time_created INTEGER);
 CREATE TABLE message(id TEXT PRIMARY KEY,session_id TEXT,time_created INTEGER,data TEXT);
 CREATE TABLE part(id TEXT PRIMARY KEY,message_id TEXT,session_id TEXT,data TEXT);
 INSERT INTO session VALUES('s','','session',1);
 INSERT INTO message VALUES('marker','s',1,'{"role":"user"}'),('after','s',2,'{"role":"assistant","parentID":"marker"}'),
 ('sibling','s',3,'{"role":"user"}');
 INSERT INTO part VALUES('p','marker','s','{"type":"compaction","auto":true}'),
 ('q','sibling','s','{"type":"text","text":"compaction"}');`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	svc, err := minerva.Open(ctx, filepath.Join(root, "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	auth := model.Auth{Principal: "owner", Owner: true, Writable: true}
	for _, tc := range []struct{ provider, path, reason, defaultScope string }{
		{"codex", codexFile, "compacted", "branch"},
		{"opencode", openCodeFile, "compaction_part", "session"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			_, err := svc.ImportPath(ctx, auth, tc.provider, "test", "sp", tc.path)
			if err != nil {
				t.Fatal(err)
			}
			key := tc.provider + ":session:s"
			id := func(native string) string {
				return app.EventID("sp", tc.provider, "test", key, tc.provider+":event:"+native)
			}
			req := model.MemoryStatusRequest{SpaceID: "sp", ConversationID: app.ConversationID("sp", tc.provider, "test", key)}
			for _, scope := range []string{tc.defaultScope, "branch"} {
				got, err := svc.MemoryStatus(ctx, auth, req)
				if err != nil || got.Reason != tc.reason || got.Accuracy != "partial" || got.Scope != scope ||
					got.Boundary == nil || got.Boundary.EventID != id("marker") || got.Preserved != nil {
					t.Fatalf("%s: %+v (%v)", scope, got, err)
				}
				req.LeafID = id("after")
			}
			if tc.provider == "opencode" {
				req.LeafID = id("sibling")
				got, err := svc.MemoryStatus(ctx, auth, req)
				if err != nil || got.Accuracy != "unknown" || got.Boundary != nil {
					t.Fatalf("explicit sibling inherited the session's compaction part: %+v (%v)", got, err)
				}
			}
		})
	}
}
