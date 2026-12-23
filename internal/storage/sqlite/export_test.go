package sqlite

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestExportPortableRawAndScope(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "data")
	b, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, sp := range []string{"a", "b"} {
		if _, err = s.db.Exec(`INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES(?,?,?,?,?)`, "art-"+sp, sp, "digest", 0, "not-included"); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec(`INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES(?,?,?,?,?,?,?)`, "conv-"+sp, sp, "provider", "origin", "external", "title", " "); err != nil {
			t.Fatal(err)
		}
		body := `{"id":"event-` + sp + `","conversation_id":"conv-` + sp + `","external_id":"x","ordinal":1,"role":"user","kind":"message","parts":[{"kind":"mystery"}]}`
		raw := []byte("{ \"original\" : [ 1, 2 ] } ")
		part := []byte(`["{ \"future\" : true }"]`)
		if _, err = s.db.Exec(`INSERT INTO events(id,conversation_id,current_revision) VALUES(?,?,1)`, "event-"+sp, "conv-"+sp); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec(`INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES(?,1,?,?,?, ?,?)`, "event-"+sp, "art-"+sp, "hash", body, raw, part); err != nil {
			t.Fatal(err)
		}
	}
	dst := filepath.Join(t.TempDir(), "export.jsonl")
	auth := model.Auth{Principal: "owner", Owner: true}
	if err = s.Export(ctx, auth, "a", dst); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 {
		t.Fatalf("records=%d: %s", len(lines), data)
	}
	var header map[string]any
	if err = json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatal(err)
	}
	if header["format"] != "minerva-jsonl" || header["space_id"] != "a" || header["raw_artifact_blobs_included"] != false {
		t.Fatalf("manifest: %#v", header)
	}
	var event map[string]any
	if err = json.Unmarshal([]byte(lines[2]), &event); err != nil {
		t.Fatal(err)
	}
	if event["event_id"] != "event-a" || event["revision"] != float64(1) {
		t.Fatalf("event: %#v", event)
	}
	if got, _ := base64.StdEncoding.DecodeString(event["raw_base64"].(string)); string(got) != "{ \"original\" : [ 1, 2 ] } " {
		t.Fatalf("raw changed: %q", got)
	}
	if got, _ := base64.StdEncoding.DecodeString(event["part_raw_base64"].(string)); string(got) != `["{ \"future\" : true }"]` {
		t.Fatalf("part raw changed: %q", got)
	}
	if strings.Contains(string(data), "event-b") {
		t.Fatal("other space leaked")
	}
	if err = s.Export(ctx, auth, "a", dst); err == nil {
		t.Fatal("existing destination overwritten")
	}
	if err = s.Export(ctx, model.Auth{Principal: "scoped", Spaces: []string{"a"}}, "a", filepath.Join(t.TempDir(), "denied")); err == nil {
		t.Fatal("non-owner export permitted")
	}
}

func TestExportStreamsLargeConversationSet(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "data")
	b, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("conv-%05d", i)
		if _, err = tx.Exec(`INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES(?, 'a','','','','','')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "large.jsonl")
	if err = s.Export(ctx, model.Auth{Principal: "owner", Owner: true}, "a", dst); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	count := 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		count++
	}
	if err = scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 5001 {
		t.Fatalf("streamed lines=%d want 5001", count)
	}
}

func TestExportDeniedMemoryReferenceDoesNotPublish(t *testing.T) {
	ctx := context.Background()
	denied := false
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && r.ObjectID == "event" && denied {
			return model.ErrDenied
		}
		if r.Operation == policy.SourceRead && r.ObjectID == "event" {
			denied = true
		}
		return nil
	})
	root := filepath.Join(t.TempDir(), "data")
	b, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, b, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stmts := []string{
		`INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES('art','a','d',0,'missing')`,
		`INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('conv','a','','','','','')`,
		`INSERT INTO events(id,conversation_id,current_revision) VALUES('event','conv',1)`,
		`INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES('event',1,'art','d','{}',X'','[]')`,
		`INSERT INTO beliefs(id,space_id,current_revision,legacy) VALUES('mem','a',1,1)`,
		`INSERT INTO belief_revisions(belief_id,revision,body,status,basis,record_kind,attribution,author,recorded_at) VALUES('mem',1,'{"id":"mem","space_id":"a","revision":1,"statement":"private","record_kind":"fact","attribution":"unknown","basis":"unclassified","status":"active","scope":{},"evidence":[{"event":{"event_id":"event","revision":1}}],"recorded_at":"2026-01-01T00:00:00Z","author":"x","legacy":true}','active','unclassified','fact','unknown','x','2026-01-01T00:00:00Z')`,
		`INSERT INTO belief_evidence(belief_id,revision,ord,event_id,event_revision) VALUES('mem',1,0,'event',1)`,
	}
	for _, q := range stmts {
		if _, err = s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	dst := filepath.Join(t.TempDir(), "denied-ref.jsonl")
	if err = s.Export(ctx, model.Auth{Principal: "owner", Owner: true}, "a", dst); err == nil {
		t.Fatal("denied memory ref exported")
	}
	if _, err = os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("published despite denied ref: %v", err)
	}
}

func TestExportGateFailureAndCancellationPublishNothing(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "data")
	b, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})
	s, err := Open(ctx, root, b, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.db.Exec(`INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES('art','a','d',0,'missing')`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('conv','a','','','','','')`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO events(id,conversation_id,current_revision) VALUES('event','conv',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES('event',1,'art','d','{}',X'','[]')`); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "denied.jsonl")
	auth := model.Auth{Principal: "owner", Owner: true}
	if err = s.Export(ctx, auth, "a", dst); err == nil {
		t.Fatal("policy denial ignored")
	}
	if _, err = os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("published on denial: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	other := filepath.Join(t.TempDir(), "cancelled.jsonl")
	if err = s.Export(cancelled, auth, "a", other); err == nil {
		t.Fatal("cancel ignored")
	}
	if _, err = os.Lstat(other); !os.IsNotExist(err) {
		t.Fatalf("published on cancellation: %v", err)
	}
}
