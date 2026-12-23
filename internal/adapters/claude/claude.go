// Package claude imports Claude Code JSONL history from a frozen snapshot.
package claude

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

type Adapter struct{}

// SessionKey identifies the main conversation for a Claude Code session.
func SessionKey(sessionID string) string { return "claude:session:" + sessionID }

func New() source.Adapter   { return &Adapter{} }
func (*Adapter) ID() string { return "claude" }
func relevant(p string) bool {
	return strings.HasSuffix(strings.ToLower(p), ".jsonl")
}
func (*Adapter) Version() string { return "4" }

func (a *Adapter) Inspect(ctx context.Context, s source.Snapshot) (source.Manifest, error) {
	m := source.Manifest{Adapter: "claude", Version: a.Version(), TextCoverage: &model.TextCoverage{}, Warnings: []source.Diagnostic{}}
	var selected []source.File
	for _, f := range s.Files {
		if relevant(f.Path) {
			selected = append(selected, f)
		}
	}
	progress := source.StartInspection(ctx, selected)
	for _, f := range s.Files {
		if err := ctx.Err(); err != nil {
			return m, err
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
		supported := s.JSONL != nil && s.ByteStart > 0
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
				return m, fmt.Errorf("claude %s line %d: invalid or oversized JSONL record", f.Path, n)
			}
			if len(b) == 0 {
				continue
			}
			var x map[string]json.RawMessage
			if json.Unmarshal(b, &x) != nil {
				file.Close()
				return m, fmt.Errorf("claude %s line %d: malformed JSONL record", f.Path, n)
			}
			progress.Record(rd.BytesRead())
			_, _, _, coverage := messageParts(x, f.Path, b)
			m.TextCoverage.Add(coverage)
			var typ string
			_ = json.Unmarshal(x["type"], &typ)
			if typ != "" {
				supported = true
			}
		}
		file.Close()
		progress.FinishFile(f)
		if supported {
			m.Warnings = append(m.Warnings, source.Diagnostic{Code: "schema_supported", File: f.Path, Message: "Claude JSONL schema detected."})
		}
	}
	if len(m.Warnings) == 0 {
		return m, fmt.Errorf("no supported Claude JSONL records found in snapshot")
	}
	return m, nil
}
func (a *Adapter) Open(ctx context.Context, s source.Snapshot, cp source.Checkpoint) (source.Stream, error) {
	if cp.Position != 0 {
		return nil, fmt.Errorf("claude adapter only supports replay from position zero")
	}
	if cp.Snapshot != "" && cp.Snapshot != s.Fingerprint {
		return nil, fmt.Errorf("checkpoint snapshot mismatch")
	}
	var files []source.File
	for _, f := range s.Files {
		if relevant(f.Path) {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no Claude JSONL files in snapshot")
	}
	t := &stream{ctx: ctx, s: s, files: files, fp: s.Fingerprint, seen: map[string]bool{}, seq: map[string]int64{}, parents: map[string]string{}, ws: map[string]*model.Workspace{}}
	if s.ByteStart > 0 {
		if s.JSONL == nil || s.JSONL.Line < 1 || len(files) != 1 {
			return nil, fmt.Errorf("invalid Claude segment position")
		}
		state, ok := claudePosition(*s.JSONL)
		if !ok {
			return nil, fmt.Errorf("invalid Claude continuation")
		}
		t.seen, t.seq, t.parents, t.ws = state.Seen, state.Seq, state.Parents, state.Workspaces
	}
	return t, nil
}

type stream struct {
	ctx         context.Context
	s           source.Snapshot
	files       []source.File
	idx         int
	f           *os.File
	r           *source.JSONLReader
	line        int64
	fp          string
	closed      bool
	seen        map[string]bool
	seq         map[string]int64
	parents     map[string]string
	pending     []byte
	pendingFile string
	pendingLine int
	ws          map[string]*model.Workspace
}

func (t *stream) open() error {
	for t.idx < len(t.files) {
		p, e := t.s.Path(t.files[t.idx])
		if e != nil {
			return e
		}
		t.f, e = os.Open(p)
		if e != nil {
			return e
		}
		t.r = source.NewJSONLReader(t.f)
		t.line = 0
		if t.s.JSONL != nil {
			t.r.SetPreviousLines(t.s.JSONL.Line)
		}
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
		if t.r == nil {
			if err := t.open(); err != nil {
				return source.Record{}, err
			}
		}
		var b []byte
		var n int
		var e error
		file := t.files[t.idx].Path
		fromPending := t.pending != nil
		if fromPending {
			b, n, file = t.pending, t.pendingLine, t.pendingFile
			t.pending = nil
		} else {
			b, n, e = t.r.NextContext(ctx)
		}
		if e == io.EOF {
			t.line = int64(t.r.LinesRead())
			t.f.Close()
			t.f = nil
			t.r = nil
			t.idx++
			continue
		}
		t.line = int64(n)
		loc := t.s.JSONLLocator(n)
		if e != nil {
			if ctx.Err() != nil {
				return source.Record{}, ctx.Err()
			}
			return source.Record{}, fmt.Errorf("claude %s line %d: invalid or oversized JSONL record", file, n)
		}
		if len(b) == 0 {
			continue
		}
		var x map[string]json.RawMessage
		if json.Unmarshal(b, &x) != nil || x == nil {
			return source.Record{}, fmt.Errorf("claude %s line %d: malformed JSONL record", file, n)
		}
		str := func(k string) string { var v string; _ = json.Unmarshal(x[k], &v); return v }
		id := str("uuid")
		session := str("sessionId")
		if session == "" {
			session = str("session_id")
		}
		if session == "" {
			session = file
		}
		agent := str("agentId")
		if agent == "" && strings.Contains("/"+filepath.ToSlash(file), "/subagents/") {
			agent = filepath.Base(file)
		}
		conv := SessionKey(session)
		if agent != "" {
			conv += "/agent:" + agent
		}
		if id == "" {
			id = fmt.Sprintf("%s:%d", file, n)
		}
		// First non-empty cwd of the conversation wins; a later different one is only flagged.
		if cwd := str("cwd"); cwd != "" {
			if w := t.ws[conv]; w == nil {
				t.ws[conv] = source.WorkspaceOf(cwd)
			} else if w.CWD != cwd {
				w.CWDChanged = true
			}
		}
		role, kind, parts, _ := messageParts(x, file, b)
		// A sidechain in a main transcript must not replace the main selected path.
		updateLeaf := model.VisibleEvent(role, kind) || (kind == "subagent" && (!t.seen[conv] || agent != ""))
		if !fromPending && (!t.seen[conv] || updateLeaf) {
			t.seen[conv] = true
			t.pending = append([]byte(nil), b...)
			t.pendingFile, t.pendingLine = file, n
			parent := str("parentSessionId")
			if parent == "" && agent != "" {
				parent = str("rootSessionId")
				if parent == "" {
					parent = str("root_session_id")
				}
			}
			if parent != "" {
				t.parents[conv] = parent
			} else {
				parent = t.parents[conv]
			}
			leaf := ""
			if updateLeaf {
				leaf = "claude:event:" + id
			}
			rec := source.Record{Conversation: &source.Conversation{Key: conv, Title: filepath.Base(file), ActiveLeafKey: leaf, Workspace: t.ws[conv], ParentKey: func() string {
				if parent != "" {
					return SessionKey(parent)
				}
				return ""
			}()}, File: file, Locator: loc}
			return rec, nil
		}
		parent := str("parentUuid")
		var at *time.Time
		var ts string
		if json.Unmarshal(x["timestamp"], &ts) == nil {
			if parsed, e := time.Parse(time.RFC3339Nano, ts); e == nil {
				at = &parsed
			}
		}
		t.seq[conv]++
		ev := &source.Event{Key: "claude:event:" + id, ConversationKey: conv, ParentKey: func() string {
			if parent != "" {
				return "claude:event:" + parent
			}
			return ""
		}(), Ordinal: t.seq[conv], Role: role, Kind: kind, OccurredAt: at, SourceTime: source.RecordTime(at), Parts: parts, Raw: append(json.RawMessage(nil), b...)}
		return source.Record{Event: ev, File: file, Locator: loc}, nil
	}
}

type conversationState struct {
	Seen       map[string]bool
	Seq        map[string]int64
	Parents    map[string]string
	Workspaces map[string]*model.Workspace
}

func claudePosition(p source.JSONLPosition) (conversationState, bool) {
	var st conversationState
	ok := p.Line > 0 && json.Unmarshal(p.State, &st) == nil && st.Seen != nil && st.Seq != nil && st.Parents != nil && st.Workspaces != nil
	return st, ok
}
func (*Adapter) ValidJSONLPosition(p source.JSONLPosition) bool {
	_, ok := claudePosition(p)
	return ok
}
func (t *stream) JSONLPosition() (source.JSONLPosition, error) {
	b, err := json.Marshal(conversationState{t.seen, t.seq, t.parents, t.ws})
	return source.JSONLPosition{Line: int(t.line), State: b}, err
}
func (t *stream) Checkpoint() source.Checkpoint { return source.Checkpoint{Snapshot: t.fp} }
func (t *stream) Close() error {
	t.closed = true
	if t.f != nil {
		return t.f.Close()
	}
	return nil
}

func messageParts(x map[string]json.RawMessage, file string, raw []byte) (string, string, []model.Part, model.TextCoverage) {
	var typ string
	_ = json.Unmarshal(x["type"], &typ)
	role := ""
	kind := typ
	parts := []model.Part{}
	var msg map[string]json.RawMessage
	_ = json.Unmarshal(x["message"], &msg)
	_ = json.Unmarshal(msg["role"], &role)
	if role != "" {
		var content json.RawMessage
		content = msg["content"]
		var text string
		if json.Unmarshal(content, &text) == nil && text != "" {
			parts = append(parts, model.Part{Kind: "text", Text: text})
		} else {
			var blocks []json.RawMessage
			if json.Unmarshal(content, &blocks) == nil {
				for _, rawBlock := range blocks {
					var bl map[string]json.RawMessage
					_ = json.Unmarshal(rawBlock, &bl)
					var bt string
					_ = json.Unmarshal(bl["type"], &bt)
					switch bt {
					case "text":
						var v string
						_ = json.Unmarshal(bl["text"], &v)
						parts = append(parts, model.Part{Kind: "text", Text: v})
					case "tool_use":
						var nm, cid string
						_ = json.Unmarshal(bl["name"], &nm)
						_ = json.Unmarshal(bl["id"], &cid)
						parts = append(parts, model.Part{Kind: "tool_use", Name: nm, CallID: cid, Raw: append(json.RawMessage(nil), rawBlock...)})
					case "tool_result":
						var cid string
						_ = json.Unmarshal(bl["tool_use_id"], &cid)
						parts = append(parts, model.Part{Kind: "tool_result", CallID: cid, Raw: append(json.RawMessage(nil), rawBlock...)})
					default:
						parts = append(parts, model.Part{Kind: "opaque", Raw: append(json.RawMessage(nil), rawBlock...)})
					}
				}
			} else if len(content) > 0 {
				parts = append(parts, model.Part{Kind: "opaque", Raw: content})
			}
		}
	} else {
		parts = append(parts, model.Part{Kind: "opaque", Raw: append(json.RawMessage(nil), raw...)})
	}
	if prompt, ok := queuedHumanPrompt(x); ok {
		role, kind, parts = "user", "user", []model.Part{{Kind: "text", Text: prompt}}
	}

	reason := ""
	var side, meta bool
	_ = json.Unmarshal(x["isSidechain"], &side)
	_ = json.Unmarshal(x["isMeta"], &meta)
	var compact bool
	_ = json.Unmarshal(x["isCompactSummary"], &compact)
	var agent string
	_ = json.Unmarshal(x["agentId"], &agent)
	if side || agent != "" || strings.Contains("/"+filepath.ToSlash(file), "/subagents/") {
		kind, reason = "subagent", "subagent"
	} else if !model.VisibleEvent(role, kind) {
		reason = "event_kind"
	} else if compact {
		reason = "compact_summary"
	}
	parts, coverage := agenttext.Normalize("claude", parts, role, reason, meta)
	return role, kind, parts, coverage
}

// queuedHumanPrompt returns the text of a message the human typed during a
// running turn; Claude Code stores it as a queued_command attachment.
func queuedHumanPrompt(x map[string]json.RawMessage) (string, bool) {
	var typ string
	_ = json.Unmarshal(x["type"], &typ)
	if typ != "attachment" {
		return "", false
	}
	var att struct {
		Type      string `json:"type"`
		Prompt    string `json:"prompt"`
		HumanTurn bool   `json:"humanTurn"`
		Origin    struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	}
	if json.Unmarshal(x["attachment"], &att) != nil {
		return "", false
	}
	if att.Type != "queued_command" || att.Origin.Kind != "human" || !att.HumanTurn || att.Prompt == "" {
		return "", false
	}
	return att.Prompt, true
}
