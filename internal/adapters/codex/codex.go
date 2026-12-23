// Package codex imports Codex rollout JSONL from a frozen snapshot.
// event_msg mirrors response_item prose; these remain opaque, unindexed events
// rather than being promoted to duplicate user-facing transcript text.
package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/YegorMy/minerva/internal/adapters/agenttext"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

// SessionKey is the conversation key used by the Codex importer.
func SessionKey(id string) string { return "codex:session:" + id }

type Adapter struct{}

func New() source.Adapter   { return &Adapter{} }
func (*Adapter) ID() string { return "codex" }
func relevant(p string) bool {
	return strings.HasSuffix(strings.ToLower(p), ".jsonl")
}
func (*Adapter) Version() string { return "3" }

func (a *Adapter) Inspect(ctx context.Context, s source.Snapshot) (source.Manifest, error) {
	m := source.Manifest{Adapter: "codex", Version: a.Version(), TextCoverage: &model.TextCoverage{}, Warnings: []source.Diagnostic{}}
	var selected []source.File
	for _, f := range s.Files {
		if relevant(f.Path) {
			selected = append(selected, f)
		}
	}
	progress := source.StartInspection(ctx, selected)
	for _, f := range s.Files {
		if e := ctx.Err(); e != nil {
			return m, e
		}
		if !relevant(f.Path) {
			continue
		}
		m.Files++
		progress.StartFile(f)
		p, err := s.Path(f)
		if err != nil {
			return m, err
		}
		file, err := os.Open(p)
		if err != nil {
			return m, err
		}
		rd := source.NewJSONLReader(file)
		supported := s.ByteStart > 0
		subagent := false
		if supported {
			state, err := segmentState(s)
			if err != nil {
				file.Close()
				return m, err
			}
			subagent = state.Subagent
		}
		for {
			if err := ctx.Err(); err != nil {
				file.Close()
				return m, err
			}
			b, n, e := rd.NextContext(ctx)
			if e == io.EOF {
				break
			}
			if e != nil {
				file.Close()
				if ctx.Err() != nil {
					return m, ctx.Err()
				}
				return m, fmt.Errorf("codex %s line %d: invalid or oversized JSONL record", f.Path, n)
			}
			if len(b) == 0 {
				continue
			}
			var x map[string]json.RawMessage
			if json.Unmarshal(b, &x) != nil {
				file.Close()
				return m, fmt.Errorf("codex %s line %d: malformed JSONL record", f.Path, n)
			}
			progress.Record(rd.BytesRead())
			var typ string
			_ = json.Unmarshal(x["type"], &typ)
			var payload map[string]json.RawMessage
			_ = json.Unmarshal(x["payload"], &payload)
			if typ == "session_meta" {
				subagent = isSubagent(payload)
			}
			_, _, _, coverage := messageParts(typ, payload, subagent, b)
			m.TextCoverage.Add(coverage)
			switch typ {
			case "session_meta", "response_item", "event_msg", "turn_context":
				supported = true
			}
		}
		file.Close()
		progress.FinishFile(f)
		if supported {
			m.Warnings = append(m.Warnings, source.Diagnostic{Code: "schema_supported", File: f.Path, Message: "Codex rollout JSONL schema detected."})
		}
	}
	m.Warnings = append(m.Warnings, source.Diagnostic{Code: "metadata_optional", Message: "Codex SQLite metadata is not imported; rollout JSONL is the transcript evidence."})
	if len(m.Warnings) == 1 {
		return m, fmt.Errorf("no supported Codex rollout JSONL records found in snapshot")
	}
	return m, nil
}
func (a *Adapter) Open(ctx context.Context, s source.Snapshot, cp source.Checkpoint) (source.Stream, error) {
	if cp.Position != 0 {
		return nil, fmt.Errorf("codex adapter only supports replay from position zero")
	}
	if cp.Snapshot != "" && cp.Snapshot != s.Fingerprint {
		return nil, fmt.Errorf("checkpoint snapshot mismatch")
	}
	var fs []source.File
	for _, f := range s.Files {
		if relevant(f.Path) {
			fs = append(fs, f)
		}
	}
	if len(fs) == 0 {
		return nil, fmt.Errorf("no Codex JSONL files in snapshot")
	}
	return &stream{ctx: ctx, s: s, files: fs, fp: s.Fingerprint}, nil
}

type stream struct {
	ctx         context.Context
	s           source.Snapshot
	files       []source.File
	i           int
	f           *os.File
	r           *source.JSONLReader
	fp          string
	closed      bool
	conv        string
	seq         int64
	previous    string
	subagent    bool
	title       string
	parent      string
	pending     []byte
	pendingFile string
	pendingLine int
	lastLine    int
	ws          *model.Workspace
}

func (t *stream) Next(ctx context.Context) (source.Record, error) {
	for {
		if e := ctx.Err(); e != nil {
			return source.Record{}, e
		}
		if t.closed {
			return source.Record{}, io.EOF
		}
		if t.r == nil {
			if t.i >= len(t.files) {
				return source.Record{}, io.EOF
			}
			p, e := t.s.Path(t.files[t.i])
			if e != nil {
				return source.Record{}, e
			}
			t.f, e = os.Open(p)
			if e != nil {
				return source.Record{}, e
			}
			t.r = source.NewJSONLReader(t.f)
			t.conv = ""
			t.seq = 0
			t.previous, t.title, t.parent, t.subagent, t.ws = "", filepath.Base(t.files[t.i].Path), "", false, nil
			if t.s.ByteStart > 0 {
				st, err := segmentState(t.s)
				if err != nil {
					return source.Record{}, err
				}
				t.conv, t.title, t.parent, t.previous, t.seq, t.subagent, t.ws = st.Conversation, st.Title, st.Parent, st.Previous, st.Seq, st.Subagent, st.Workspace
				t.r.SetPreviousLines(t.s.JSONL.Line)
			}
		}
		var b []byte
		var n int
		var e error
		file := t.files[t.i].Path
		fromPending := t.pending != nil
		if fromPending {
			b, n, file = t.pending, t.pendingLine, t.pendingFile
			t.pending = nil
		} else {
			b, n, e = t.r.NextContext(ctx)
		}
		loc := t.s.JSONLLocator(n)
		if e == io.EOF {
			t.lastLine = t.r.LinesRead()
			t.f.Close()
			t.f = nil
			t.r = nil
			t.i++
			continue
		}
		if e != nil {
			if ctx.Err() != nil {
				return source.Record{}, ctx.Err()
			}
			return source.Record{}, fmt.Errorf("codex %s line %d: invalid or oversized JSONL record", file, n)
		}
		if len(b) == 0 {
			continue
		}
		var x map[string]json.RawMessage
		if json.Unmarshal(b, &x) != nil || x == nil {
			return source.Record{}, fmt.Errorf("codex %s line %d: malformed JSONL record", file, n)
		}
		var typ string
		_ = json.Unmarshal(x["type"], &typ)
		var payload map[string]json.RawMessage
		_ = json.Unmarshal(x["payload"], &payload)
		if typ == "session_meta" {
			var id, cwd string
			_ = json.Unmarshal(payload["id"], &id)
			_ = json.Unmarshal(payload["cwd"], &cwd)
			if id == "" {
				id = fmt.Sprintf("%s:%d", file, n)
			}
			t.conv = SessionKey(id)
			if cwd != "" {
				t.title = filepath.Base(cwd)
				t.ws = source.WorkspaceOf(cwd)
			}
			_ = json.Unmarshal(payload["forked_from_id"], &t.parent)
			t.subagent = isSubagent(payload)
		}
		if t.conv == "" {
			t.conv = SessionKey(strings.TrimSuffix(filepath.Base(file), ".jsonl"))
		}
		role, kind, parts, _ := messageParts(typ, payload, t.subagent, b)
		var id string
		_ = json.Unmarshal(payload["id"], &id)
		if id == "" {
			_ = json.Unmarshal(x["id"], &id)
		}
		if id == "" {
			id = fmt.Sprintf("%s:%d", file, n)
		}
		if !fromPending {
			t.pending = append([]byte(nil), b...)
			t.pendingFile, t.pendingLine = file, n
			parent := ""
			if t.parent != "" {
				parent = SessionKey(t.parent)
			}
			return source.Record{Conversation: &source.Conversation{Key: t.conv, Title: t.title, Workspace: t.ws, ParentKey: parent, ActiveLeafKey: "codex:event:" + id}, File: file, Locator: loc}, nil
		}
		var parent string
		for _, k := range []string{"parent_id", "previous_item_id", "parentId"} {
			if json.Unmarshal(x[k], &parent) == nil && parent != "" {
				break
			}
		}
		if parent == "" {
			parent = t.previous
		}
		t.previous = id
		t.seq++
		var at *time.Time
		var stamp string
		_ = json.Unmarshal(x["timestamp"], &stamp)
		if p, e := time.Parse(time.RFC3339Nano, stamp); e == nil {
			at = &p
		}
		return source.Record{Event: &source.Event{Key: "codex:event:" + id, ConversationKey: t.conv, ParentKey: func() string {
			if parent != "" {
				return "codex:event:" + parent
			}
			return ""
		}(), Ordinal: t.seq, Role: role, Kind: kind, OccurredAt: at, SourceTime: source.RecordTime(at), Parts: parts, Raw: append(json.RawMessage(nil), b...)}, File: file, Locator: loc}, nil
	}
}

type rolloutState struct {
	Conversation, Title, Parent, Previous string
	Seq                                   int64
	Subagent                              bool
	Workspace                             *model.Workspace
}

func segmentState(s source.Snapshot) (rolloutState, error) {
	var st rolloutState
	if s.JSONL == nil || len(s.Files) != 1 || !decodePosition(*s.JSONL, &st) {
		return st, fmt.Errorf("invalid Codex continuation")
	}
	return st, nil
}
func decodePosition(p source.JSONLPosition, st *rolloutState) bool {
	return p.Line > 0 && json.Unmarshal(p.State, st) == nil && st.Conversation != "" && st.Previous != "" && st.Seq > 0
}
func (*Adapter) ValidJSONLPosition(p source.JSONLPosition) bool {
	var st rolloutState
	return decodePosition(p, &st)
}
func (t *stream) JSONLPosition() (source.JSONLPosition, error) {
	b, err := json.Marshal(rolloutState{t.conv, t.title, t.parent, t.previous, t.seq, t.subagent, t.ws})
	return source.JSONLPosition{Line: t.lastLine, State: b}, err
}
func (t *stream) Checkpoint() source.Checkpoint { return source.Checkpoint{Snapshot: t.fp} }
func (t *stream) Close() error {
	t.closed = true
	if t.f != nil {
		return t.f.Close()
	}
	return nil
}

func messageParts(typ string, payload map[string]json.RawMessage, subagent bool, rawRecord []byte) (string, string, []model.Part, model.TextCoverage) {
	kind := typ
	if kind == "" {
		kind = "unknown"
	}
	role := ""
	parts := []model.Part{}
	// response_item records carry the authoritative user/assistant/tool content.
	if typ == "response_item" {
		var itype string
		_ = json.Unmarshal(payload["type"], &itype)
		switch itype {
		case "message":
			_ = json.Unmarshal(payload["role"], &role)
			var text string
			if json.Unmarshal(payload["content"], &text) == nil {
				if text != "" {
					parts = append(parts, model.Part{Kind: "text", Text: text})
				}
			} else {
				var blocks []json.RawMessage
				if json.Unmarshal(payload["content"], &blocks) == nil {
					for _, raw := range blocks {
						var block map[string]json.RawMessage
						_ = json.Unmarshal(raw, &block)
						var bt string
						_ = json.Unmarshal(block["type"], &bt)
						var v string
						_ = json.Unmarshal(block["text"], &v)
						if (bt == "input_text" || bt == "output_text") && v != "" {
							parts = append(parts, model.Part{Kind: "text", Text: v})
						} else {
							parts = append(parts, model.Part{Kind: "opaque", Raw: append(json.RawMessage(nil), raw...)})
						}
					}
				} else {
					parts = append(parts, model.Part{Kind: "opaque", Raw: append(json.RawMessage(nil), payload["content"]...)})
				}
			}
		case "function_call":
			var name, cid string
			_ = json.Unmarshal(payload["name"], &name)
			_ = json.Unmarshal(payload["call_id"], &cid)
			role = "assistant"
			parts = append(parts, model.Part{Kind: "tool_use", Name: name, CallID: cid, Raw: append(json.RawMessage(nil), payload["arguments"]...)})
		case "function_call_output":
			var cid string
			_ = json.Unmarshal(payload["call_id"], &cid)
			role = "tool"
			var out string
			_ = json.Unmarshal(payload["output"], &out)
			parts = append(parts, model.Part{Kind: "tool_result", CallID: cid, Text: out, Raw: append(json.RawMessage(nil), payload["output"]...)})
		default:
			parts = append(parts, model.Part{Kind: "opaque", Raw: append(json.RawMessage(nil), rawRecord...)})
		}
	} else {
		parts = append(parts, model.Part{Kind: "opaque", Raw: append(json.RawMessage(nil), rawRecord...)})
	}

	reason := ""
	var channel string
	_ = json.Unmarshal(payload["channel"], &channel)
	if subagent {
		kind, reason = "subagent", "subagent"
	} else if channel == "analysis" {
		kind, reason = "analysis", "analysis"
	} else if !model.VisibleEvent(role, kind) {
		reason = "event_kind"
	}
	parts, coverage := agenttext.Normalize("codex", parts, role, reason, false)
	return role, kind, parts, coverage
}

func isSubagent(payload map[string]json.RawMessage) bool {
	var parent string
	_ = json.Unmarshal(payload["parent_thread_id"], &parent)
	if parent != "" {
		return true
	}
	var source map[string]json.RawMessage
	_ = json.Unmarshal(payload["source"], &source)
	return len(source["subagent"]) > 0 && string(source["subagent"]) != "null"
}
