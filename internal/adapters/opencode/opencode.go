// Package opencode reads frozen OpenCode V2 SQLite history databases. JSON
// session exports are intentionally unsupported.
package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
	_ "modernc.org/sqlite"
)

type Adapter struct{}

type streamError struct{ code string }

func (e *streamError) Error() string { return "OpenCode history import failed: " + e.code }

func New() source.Adapter   { return &Adapter{} }
func (*Adapter) ID() string { return "opencode" }

func isDB(f source.File) bool {
	return strings.EqualFold(filepath.Ext(f.Path), ".db") || strings.EqualFold(filepath.Ext(f.Path), ".sqlite") || strings.EqualFold(filepath.Ext(f.Path), ".sqlite3")
}

func openDB(s source.Snapshot, f source.File) (*sql.DB, error) {
	p, err := s.Path(f)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: p}
	q := u.Query()
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(1)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open OpenCode snapshot database")
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

func schema(ctx context.Context, db *sql.DB) error {
	for table, required := range map[string][]string{"session": {"id", "parent_id", "title", "time_created"}, "message": {"id", "session_id", "time_created", "data"}, "part": {"id", "message_id", "session_id", "data"}} {
		rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
		if err != nil {
			return fmt.Errorf("unsupported OpenCode schema")
		}
		got := map[string]bool{}
		for rows.Next() {
			var cid, notnull, pk int
			var name, typ string
			var d any
			if err = rows.Scan(&cid, &name, &typ, &notnull, &d, &pk); err != nil {
				break
			}
			got[name] = true
		}
		rowsErr := rows.Err()
		rows.Close()
		if err != nil || rowsErr != nil {
			return fmt.Errorf("unsupported OpenCode schema")
		}
		for _, c := range required {
			if !got[c] {
				return fmt.Errorf("unsupported OpenCode schema")
			}
		}
	}
	return nil
}

func (*Adapter) Version() string { return "2" }

func (a *Adapter) Inspect(ctx context.Context, s source.Snapshot) (source.Manifest, error) {
	m := source.Manifest{Adapter: "opencode", Version: a.Version(), Warnings: []source.Diagnostic{}}
	var selected []source.File
	for _, f := range s.Files {
		if isDB(f) {
			selected = append(selected, f)
		}
	}
	progress := source.Progress{Phase: source.Inspecting, FilesTotal: int64(len(selected))}
	source.ReportProgress(ctx, progress)
	for _, f := range s.Files {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		if !isDB(f) {
			continue
		}
		progress.File = f.Path
		source.ReportProgress(ctx, progress)
		db, e := openDB(s, f)
		if e != nil {
			m.Warnings = append(m.Warnings, source.Diagnostic{Code: "unsupported_database", File: f.Path, Message: "Snapshot is not a supported OpenCode V2 database."})
			progress.FilesDone++
			source.ReportProgress(ctx, progress)
			continue
		}
		e = schema(ctx, db)
		db.Close()
		progress.FilesDone++
		source.ReportProgress(ctx, progress)
		if e != nil {
			m.Warnings = append(m.Warnings, source.Diagnostic{Code: "unsupported_schema", File: f.Path, Message: "Snapshot does not have the supported OpenCode V2 schema."})
			continue
		}
		m.Files++
	}
	if m.Files == 0 && len(m.Warnings) == 0 {
		m.Warnings = append(m.Warnings, source.Diagnostic{Code: "no_history", Message: "No OpenCode V2 database found in snapshot."})
	}
	if m.Files == 0 {
		return m, &streamError{code: "no supported V2 SQLite database found"}
	}
	return m, nil
}

func (*Adapter) Open(ctx context.Context, s source.Snapshot, cp source.Checkpoint) (source.Stream, error) {
	if cp.Position != 0 {
		return nil, fmt.Errorf("opencode adapter only supports replay from position zero")
	}
	if cp.Snapshot != "" && cp.Snapshot != s.Fingerprint {
		return nil, fmt.Errorf("checkpoint snapshot mismatch")
	}
	var files []source.File
	for _, f := range s.Files {
		if isDB(f) {
			files = append(files, f)
		}
	}
	return &stream{ctx: ctx, s: s, files: files, fp: s.Fingerprint}, nil
}

type stream struct {
	ctx      context.Context
	s        source.Snapshot
	files    []source.File
	idx      int
	fp       string
	db       *sql.DB
	sessions *sql.Rows
	messages *sql.Rows
	current  string
	file     string
	pending  *source.Record
	ordinal  int64
	closed   bool
	rawUsed  int
}

func (t *stream) startDB() error {
	for t.idx < len(t.files) {
		f := t.files[t.idx]
		db, e := openDB(t.s, f)
		if e != nil {
			return &streamError{code: "unable to open snapshot database"}
		}
		if e = schema(t.ctx, db); e != nil {
			db.Close()
			return &streamError{code: "unsupported V2 SQLite schema"}
		}
		r, e := db.QueryContext(t.ctx, "SELECT id,COALESCE(parent_id,''),COALESCE(title,'') FROM session ORDER BY time_created,id")
		if e != nil {
			db.Close()
			return &streamError{code: "unable to read sessions"}
		}
		t.db, t.sessions, t.file = db, r, f.Path
		return nil
	}
	return io.EOF
}

func (t *stream) Next(ctx context.Context) (source.Record, error) {
	for {
		if err := ctx.Err(); err != nil {
			return source.Record{}, err
		}
		if t.closed {
			return source.Record{}, io.EOF
		}
		if t.pending != nil {
			r := *t.pending
			t.pending = nil
			return r, nil
		}
		if t.db == nil {
			if e := t.startDB(); e != nil {
				return source.Record{}, e
			}
		}
		if t.messages == nil {
			if t.sessions.Next() {
				var id, parent, title string
				if e := t.sessions.Scan(&id, &parent, &title); e != nil {
					return source.Record{}, &streamError{code: "unable to read session row"}
				}
				t.current = id
				t.ordinal = 0
				t.rawUsed = 0
				convKey := "opencode:session:" + id
				parentKey := ""
				if parent != "" {
					parentKey = "opencode:session:" + parent
				}
				t.pending = &source.Record{Conversation: &source.Conversation{Key: convKey, Title: title, ParentKey: parentKey}, File: t.file, Locator: "session:" + id}
				r, e := t.db.QueryContext(ctx, "SELECT id,data FROM message WHERE session_id=? ORDER BY time_created,id", id)
				if e != nil {
					return source.Record{}, &streamError{code: "unable to read messages"}
				}
				t.messages = r
				out := *t.pending
				t.pending = nil
				return out, nil
			}
			if e := t.sessions.Err(); e != nil {
				return source.Record{}, &streamError{code: "unable to read sessions"}
			}
			t.sessions.Close()
			t.sessions = nil
			t.db.Close()
			t.db = nil
			t.idx++
			continue
		}
		if !t.messages.Next() {
			if e := t.messages.Err(); e != nil {
				return source.Record{}, &streamError{code: "unable to read messages"}
			}
			t.messages.Close()
			t.messages = nil
			continue
		}
		var id string
		var raw []byte
		if e := t.messages.Scan(&id, &raw); e != nil {
			return source.Record{}, &streamError{code: "unable to read message row"}
		}
		if len(raw) > source.MaxRecordBytes {
			return source.Record{}, &streamError{code: "message exceeds maximum record size"}
		}
		var data map[string]json.RawMessage
		if json.Unmarshal(raw, &data) != nil {
			return source.Record{}, &streamError{code: "malformed message JSON"}
		}
		role := str(data["role"])
		kind := str(data["type"])
		if kind == "" {
			kind = role
		}
		created := timeFrom(data["time"])
		if created == nil {
			created = timeFrom(data["time_created"])
		}
		parent := str(data["parentID"])
		parts := []model.Part{}
		used := len(raw)
		rows, e := t.db.QueryContext(ctx, "SELECT id,session_id,message_id,data FROM part WHERE message_id=? ORDER BY id", id)
		if e != nil {
			return source.Record{}, &streamError{code: "unable to read parts"}
		}
		for rows.Next() {
			var pid, sessionID, messageID string
			var pr []byte
			if e = rows.Scan(&pid, &sessionID, &messageID, &pr); e != nil {
				break
			}
			decoded, e2 := decodePart(pr, pid)
			if e2 != nil {
				e = fmt.Errorf("malformed")
				break
			}
			if len(decoded) > 0 {
				used += len(decoded[0].Raw)
			}
			if used > source.MaxRecordBytes {
				e = fmt.Errorf("oversized")
				break
			}
			parts = append(parts, decoded...)
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		if e != nil {
			if e.Error() == "oversized" {
				return source.Record{}, &streamError{code: "message and parts exceed maximum record size"}
			}
			return source.Record{}, &streamError{code: "malformed part JSON"}
		}
		t.ordinal++
		return source.Record{Event: &source.Event{Key: "opencode:event:" + id, ConversationKey: "opencode:session:" + t.current, ParentKey: func() string {
			if parent != "" {
				return "opencode:event:" + parent
			}
			return ""
		}(), Ordinal: t.ordinal, Role: role, Kind: kind, OccurredAt: created, Parts: parts, Raw: append(json.RawMessage(nil), raw...)}, File: t.file, Locator: "message:" + id}, nil
	}
}

func str(b json.RawMessage) string { var s string; _ = json.Unmarshal(b, &s); return s }
func timeFrom(b json.RawMessage) *time.Time {
	if len(b) == 0 {
		return nil
	}
	var v struct {
		Created int64 `json:"created"`
	}
	if json.Unmarshal(b, &v) == nil && v.Created > 0 {
		t := time.UnixMilli(v.Created).UTC()
		return &t
	}
	var n int64
	if json.Unmarshal(b, &n) == nil && n > 0 {
		t := time.UnixMilli(n).UTC()
		return &t
	}
	var s string
	if json.Unmarshal(b, &s) == nil {
		if t, e := time.Parse(time.RFC3339Nano, s); e == nil {
			return &t
		}
	}
	return nil
}
func decodePart(b []byte, id string) ([]model.Part, error) {
	var d map[string]json.RawMessage
	if json.Unmarshal(b, &d) != nil {
		return nil, fmt.Errorf("invalid")
	}
	// Row identity is separate from the exact stored JSON representation.
	// Never hydrate and re-marshal data while labeling it as original bytes.
	typ := str(d["type"])
	p := model.Part{SourceID: id, Kind: "opaque", Raw: append(json.RawMessage(nil), b...)}
	switch typ {
	case "text":
		p.Kind = "text"
		p.Text = str(d["text"])
	case "tool":
		p.CallID = str(d["callID"])
		state := d["state"]
		var st map[string]json.RawMessage
		if json.Unmarshal(state, &st) == nil {
			status := str(st["status"])
			p.Name = str(d["tool"])
			switch status {
			case "completed", "error":
				p.Kind = "tool_result"
			case "pending", "running":
				p.Kind = "tool_use"
			default:
				return []model.Part{p}, nil
			}
			if status == "completed" || status == "error" {
				result := p
				result.Text = str(st["output"])
				if status == "error" {
					result.Text = str(st["error"])
				}
				request := p
				request.Kind = "tool_use"
				return []model.Part{request, result}, nil
			}
		}
	}
	return []model.Part{p}, nil
}

func (t *stream) Checkpoint() source.Checkpoint { return source.Checkpoint{Snapshot: t.fp} }
func (t *stream) Close() error {
	t.closed = true
	var e error
	if t.messages != nil {
		e = t.messages.Close()
	}
	if t.sessions != nil {
		if x := t.sessions.Close(); e == nil {
			e = x
		}
	}
	if t.db != nil {
		if x := t.db.Close(); e == nil {
			e = x
		}
	}
	return e
}
