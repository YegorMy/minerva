package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/source"
	_ "modernc.org/sqlite"
)

func fixture(t *testing.T, setup string) (source.Snapshot, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "history.db")
	db, e := sql.Open("sqlite", path)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(setup); e != nil {
		t.Fatal(e)
	}
	db.Close()
	st, e := os.Stat(path)
	if e != nil {
		t.Fatal(e)
	}
	return source.Snapshot{Root: root, Fingerprint: "frozen", Files: []source.File{{Path: "history.db", Size: st.Size()}}}, path
}

const schemaSQL = `CREATE TABLE session(id TEXT PRIMARY KEY,project_id TEXT,workspace_id TEXT,parent_id TEXT,slug TEXT,directory TEXT,title TEXT,version TEXT,time_created INTEGER,time_updated INTEGER);
CREATE TABLE message(id TEXT PRIMARY KEY,session_id TEXT,time_created INTEGER,time_updated INTEGER,data TEXT);
CREATE TABLE part(id TEXT PRIMARY KEY,message_id TEXT,session_id TEXT,time_created INTEGER,time_updated INTEGER,data TEXT);`

func TestStreamPreservesOrderedRawAndToolParts(t *testing.T) {
	s, _ := fixture(t, schemaSQL+`
INSERT INTO session VALUES('child','p',NULL,'parent','s','/x','Child','2',20,20),('parent','p',NULL,NULL,'s','/x','Parent','2',10,10);
INSERT INTO message VALUES('m2','child',22,22,'{"role":"assistant","parentID":"m1","time":{"created":22}}'),('m1','parent',11,11,'{"role":"user","time":{"created":11}}');
	INSERT INTO part VALUES('z','m2','child',22,22,'{"type":"tool","tool":"shell","callID":"c1","state":{"status":"completed","input":{"cmd":"pwd"},"output":"done","time":{"start":1,"end":2}}}'),('a','m2','child',22,22,'{"type":"text","text":"hello","time":{"start":1}}'),('u','m1','parent',11,11,'{"type":"future","value":7}');`)
	st, e := New().Open(context.Background(), s, source.Checkpoint{})
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	var rec []source.Record
	for {
		r, e := st.Next(context.Background())
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		rec = append(rec, r)
	}
	if len(rec) != 4 {
		t.Fatalf("records=%d", len(rec))
	}
	if rec[0].Conversation.Title != "Parent" || rec[0].Conversation.Key != "opencode:session:parent" {
		t.Fatalf("first conversation: %+v", rec[0])
	}
	if rec[1].Event == nil || rec[1].Event.Parts[0].Kind != "opaque" {
		t.Fatalf("opaque part lost: %+v", rec[1])
	}
	var opaque map[string]json.RawMessage
	if json.Unmarshal(rec[1].Event.Parts[0].Raw, &opaque) != nil || rec[1].Event.Parts[0].SourceID != "u" || string(rec[1].Event.Parts[0].Raw) != `{"type":"future","value":7}` || string(opaque["value"]) != `7` {
		t.Fatalf("opaque part raw data lost fields: %s", rec[1].Event.Parts[0].Raw)
	}
	if rec[2].Conversation.ParentKey != "opencode:session:parent" {
		t.Fatalf("native parent session lost: %+v", rec[2].Conversation)
	}
	ev := rec[3].Event
	if ev == nil || ev.Key != "opencode:event:m2" || ev.ParentKey != "opencode:event:m1" || len(ev.Parts) != 3 {
		t.Fatalf("event: %+v", ev)
	}
	if ev.Parts[0].Kind != "text" || ev.Parts[1].Kind != "tool_use" || ev.Parts[2].Kind != "tool_result" || ev.Parts[1].CallID != "c1" || ev.Parts[2].CallID != "c1" || ev.Parts[1].Name != "shell" || ev.Parts[2].Name != "shell" || ev.Parts[2].Text != "done" || string(ev.Parts[1].Raw) != string(ev.Parts[2].Raw) {
		t.Fatalf("parts: %+v", ev.Parts)
	}
	var toolRaw map[string]json.RawMessage
	var toolState map[string]json.RawMessage
	if json.Unmarshal(ev.Parts[1].Raw, &toolRaw) != nil || json.Unmarshal(toolRaw["state"], &toolState) != nil || ev.Parts[1].SourceID != "z" || len(toolState["time"]) == 0 || len(toolRaw["id"]) != 0 {
		t.Fatalf("tool raw JSON lost original fields: %s", ev.Parts[1].Raw)
	}
	if string(ev.Raw) != `{"role":"assistant","parentID":"m1","time":{"created":22}}` {
		t.Fatalf("raw not exact: %s", ev.Raw)
	}
}

func TestBadSchemaIsSafeWarning(t *testing.T) {
	s, _ := fixture(t, "CREATE TABLE session(id TEXT);")
	m, e := New().Inspect(context.Background(), s)
	if e == nil {
		t.Fatal("expected unsupported-schema error")
	}
	if m.Files != 0 || len(m.Warnings) != 1 || strings.Contains(m.Warnings[0].Message, "session") && strings.Contains(m.Warnings[0].Message, "id") {
		t.Fatalf("manifest: %+v", m)
	}
	if _, e = New().Open(context.Background(), s, source.Checkpoint{}); e != nil {
		t.Fatal(e)
	}
	st, _ := New().Open(context.Background(), s, source.Checkpoint{})
	defer st.Close()
	_, e = st.Next(context.Background())
	if e == nil || strings.Contains(e.Error(), "content") {
		t.Fatalf("expected safe schema error, got %v", e)
	}
}

func TestMalformedDataAndCancellation(t *testing.T) {
	s, _ := fixture(t, schemaSQL+`INSERT INTO session VALUES('s','p',NULL,NULL,'s','/x','T','2',1,1);INSERT INTO message VALUES('m','s',1,1,'{bad');`)
	st, e := New().Open(context.Background(), s, source.Checkpoint{})
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	_, _ = st.Next(context.Background())
	_, e = st.Next(context.Background())
	var typedErr *streamError
	if !errors.As(e, &typedErr) || strings.Contains(e.Error(), "{bad") {
		t.Fatalf("expected safe malformed JSON error, got %v", e)
	}
	cancel, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	if _, e = st.Next(cancel); e == nil {
		t.Fatal("expected canceled context")
	}
}

func TestOpenUsesReadOnlyQueryOnlyConnection(t *testing.T) {
	s, path := fixture(t, schemaSQL)
	db, err := openDB(s, s.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var queryOnly int
	if err := db.QueryRow("PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
		t.Fatalf("query_only=%d err=%v", queryOnly, err)
	}
	if _, err := db.Exec("CREATE TABLE forbidden(x)"); err == nil {
		t.Fatal("read-only connection allowed a write")
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() == 0 {
		t.Fatal("fixture unexpectedly empty")
	}
}

func TestMalformedPartIsSafeError(t *testing.T) {
	s, _ := fixture(t, schemaSQL+`INSERT INTO session VALUES('s','p',NULL,NULL,'s','/x','T','2',1,1);INSERT INTO message VALUES('m','s',1,1,'{"role":"user","time":{"created":1}}');INSERT INTO part VALUES('p','m','s',1,1,'{bad');`)
	st, err := New().Open(context.Background(), s, source.Checkpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _ = st.Next(context.Background())
	_, err = st.Next(context.Background())
	var typedErr *streamError
	if !errors.As(err, &typedErr) || strings.Contains(err.Error(), "{bad") {
		t.Fatalf("expected safe malformed-part error, got %v", err)
	}
}

func TestOversizedMessageAndPartAreSafeErrors(t *testing.T) {
	large := strings.Repeat("x", source.MaxRecordBytes)
	for _, tc := range []struct {
		name, message, part string
	}{
		{name: "message", message: `{"role":"user","text":"` + large + `"}`},
		{name: "part", message: `{"role":"user"}`, part: `{"type":"text","text":"` + large + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := schemaSQL + `INSERT INTO session VALUES('s','p',NULL,NULL,'s','/x','T','2',1,1);INSERT INTO message VALUES('m','s',1,1,'` + tc.message + `');`
			if tc.part != "" {
				setup += `INSERT INTO part VALUES('p','m','s',1,1,'` + tc.part + `');`
			}
			s, _ := fixture(t, setup)
			st, err := New().Open(context.Background(), s, source.Checkpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			_, _ = st.Next(context.Background())
			_, err = st.Next(context.Background())
			var typedErr *streamError
			if !errors.As(err, &typedErr) || strings.Contains(err.Error(), large[:32]) {
				t.Fatalf("expected safe size error, got %v", err)
			}
		})
	}
}

func TestRejectCheckpointAndJSONHelpers(t *testing.T) {
	s, _ := fixture(t, schemaSQL)
	if _, e := New().Open(context.Background(), s, source.Checkpoint{Position: 1}); e == nil {
		t.Fatal("accepted nonzero checkpoint")
	}
	raw := json.RawMessage(`{"created":1234}`)
	if got := timeFrom(raw); got == nil || got.UnixMilli() != 1234 {
		t.Fatalf("time=%v", got)
	}
}

func TestToolStatesMapWithoutGuessingUnknownStates(t *testing.T) {
	cases := []struct {
		json, result string
		kinds        []string
	}{
		{`{"type":"tool","tool":"shell","callID":"c","state":{"status":"pending","input":{"cmd":"ls"}}}`, "", []string{"tool_use"}},
		{`{"type":"tool","tool":"shell","callID":"c","state":{"status":"completed","input":{},"output":"done"}}`, "done", []string{"tool_use", "tool_result"}},
		{`{"type":"tool","tool":"shell","callID":"c","state":{"status":"error","input":{},"error":"failed"}}`, "failed", []string{"tool_use", "tool_result"}},
		{`{"type":"tool","tool":"shell","callID":"c","state":{"status":"future","value":1}}`, "", []string{"opaque"}},
	}
	for _, tc := range cases {
		p, err := decodePart([]byte(tc.json), "p")
		if err != nil {
			t.Fatal(err)
		}
		if len(p) != len(tc.kinds) {
			t.Errorf("decodePart(%s) = %+v", tc.json, p)
			continue
		}
		for i, part := range p {
			if part.Kind != tc.kinds[i] || part.CallID != "c" || part.Name != "shell" {
				t.Errorf("decodePart(%s) part[%d] = %+v", tc.json, i, part)
			}
			var full map[string]json.RawMessage
			if json.Unmarshal(part.Raw, &full) != nil || part.SourceID != "p" || string(part.Raw) != tc.json || len(full["state"]) == 0 {
				t.Errorf("decodePart(%s) changed original raw bytes: %s", tc.json, part.Raw)
			}
			if i > 0 && string(part.Raw) != string(p[0].Raw) {
				t.Errorf("tool use/result raw differ: %s != %s", p[0].Raw, part.Raw)
			}
		}
		if tc.result != "" && p[1].Text != tc.result {
			t.Errorf("result text = %q, want %q", p[1].Text, tc.result)
		}
	}
}
