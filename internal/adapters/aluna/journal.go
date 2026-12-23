// Package aluna imports the harness's append-only aluna-journal/1 sessions.
package aluna

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

type Adapter struct{}

func New() source.Adapter         { return Adapter{} }
func (Adapter) ID() string        { return "aluna" }
func (Adapter) Version() string   { return "aluna-journal/1" }
func SessionKey(id string) string { return "aluna:session:" + id }

// sideAuthor reads the author a side-conversation row must carry; a row without
// a complete author is refused.
func sideAuthor(data json.RawMessage) (*model.Author, bool) {
	var d struct{ Author *model.Author }
	if json.Unmarshal(data, &d) != nil || d.Author == nil || strings.TrimSpace(d.Author.Participant) == "" || strings.TrimSpace(d.Author.Engine) == "" || strings.TrimSpace(d.Author.Model) == "" {
		return nil, false
	}
	return d.Author, true
}

// RecordError identifies a rejected journal row without exposing its contents.
type RecordError struct {
	Code string
	Line int
}

func (e *RecordError) Error() string { return fmt.Sprintf("%s at line %d", e.Code, e.Line) }

type journalRecord struct {
	ConversationID string          `json:"conversation_id"`
	EventID        string          `json:"event_id"`
	TurnID         string          `json:"turn_id"`
	Role           string          `json:"role"`
	Kind           string          `json:"kind"`
	Time           string          `json:"time"`
	Text           string          `json:"text"`
	Data           json.RawMessage `json:"data"`
}

// A retained byte segment continues the same parent chain, working directory,
// conversation kind, parent conversation, and physical line numbers as the
// complete journal.
type position struct {
	Previous  string
	Workspace *model.Workspace
	Side      bool `json:",omitempty"`
	// Parent is the session key of the conversation a side journal was opened from.
	Parent string `json:",omitempty"`
}
type stream struct {
	reportWarnings bool
	snapshot       source.Snapshot
	nextFile       int
	file           *os.File
	reader         *source.JSONLReader
	state          position
	line           int
	pending        source.Record
}

func (a Adapter) Inspect(ctx context.Context, s source.Snapshot) (source.Manifest, error) {
	m := source.Manifest{Adapter: a.ID(), Version: a.Version(), Files: len(s.Files)}
	st, err := a.open(ctx, s, source.Checkpoint{})
	if err != nil {
		return m, err
	}
	defer st.Close()
	st.reportWarnings = true
	for {
		r, err := st.Next(ctx)
		if err == io.EOF {
			return m, nil
		}
		if err != nil {
			return m, err
		}
		if r.Warning != nil {
			m.Warnings = append(m.Warnings, *r.Warning)
		}
	}
}
func (Adapter) ValidJSONLPosition(p source.JSONLPosition) bool {
	var st position
	return p.Line > 0 && json.Unmarshal(p.State, &st) == nil && len(p.State) > 0 && p.State[0] == '{'
}
func (a Adapter) Open(ctx context.Context, s source.Snapshot, cp source.Checkpoint) (source.Stream, error) {
	return a.open(ctx, s, cp)
}
func (a Adapter) open(ctx context.Context, s source.Snapshot, cp source.Checkpoint) (*stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cp.Position != 0 || (cp.Snapshot != "" && cp.Snapshot != s.Fingerprint) {
		return nil, fmt.Errorf("invalid Aluna checkpoint")
	}
	st := &stream{snapshot: s}
	if s.ByteStart != 0 {
		if len(s.Files) != 1 || s.JSONL == nil || !a.ValidJSONLPosition(*s.JSONL) {
			return nil, fmt.Errorf("invalid Aluna continuation")
		}
		st.line = s.JSONL.Line
		if err := json.Unmarshal(s.JSONL.State, &st.state); err != nil {
			return nil, err
		}
	}
	return st, nil
}
func (st *stream) Checkpoint() source.Checkpoint {
	return source.Checkpoint{Snapshot: st.snapshot.Fingerprint}
}
func (st *stream) Close() error {
	st.nextFile = len(st.snapshot.Files)
	st.pending = source.Record{}
	if st.file == nil {
		return nil
	}
	err := st.file.Close()
	st.file = nil
	return err
}
func (st *stream) JSONLPosition() (source.JSONLPosition, error) {
	b, err := json.Marshal(st.state)
	return source.JSONLPosition{Line: st.line, State: b}, err
}
func (st *stream) Next(ctx context.Context) (source.Record, error) {
	for {
		if err := ctx.Err(); err != nil {
			return source.Record{}, err
		}
		if st.pending.Event != nil {
			r := st.pending
			st.pending = source.Record{}
			return r, nil
		}
		if st.file == nil {
			if st.nextFile == len(st.snapshot.Files) {
				return source.Record{}, io.EOF
			}
			name, err := st.snapshot.Path(st.snapshot.Files[st.nextFile])
			if err != nil {
				return source.Record{}, err
			}
			f, err := os.Open(name)
			if err != nil {
				return source.Record{}, err
			}
			if st.nextFile != 0 {
				st.state = position{}
				st.line = 0
			}
			st.file = f
			st.reader = source.NewJSONLReader(f)
			st.reader.SetPreviousLines(st.line)
			st.nextFile++
		}
		file := st.snapshot.Files[st.nextFile-1].Path
		raw, n, err := st.reader.NextCompleteContext(ctx)
		if err == io.EOF {
			st.file.Close()
			st.file = nil
			continue
		}
		if err != nil {
			return source.Record{}, err
		}
		st.line = n
		loc := st.snapshot.JSONLLocator(n)
		var row journalRecord
		trimmed := bytes.TrimSpace(raw)
		decodeErr := json.Unmarshal(trimmed, &row)
		if len(trimmed) == 0 || trimmed[0] != '{' || (decodeErr != nil && !json.Valid(trimmed)) {
			if !st.reportWarnings {
				continue
			}
			return source.Record{File: file, Locator: loc, Warning: &source.Diagnostic{Code: "torn_line", File: file, Line: n, Message: "Skipped invalid journal line."}}, nil
		}
		if decodeErr != nil || row.ConversationID != strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)) || row.EventID != fmt.Sprintf("e%06d", n) || row.Kind == "" {
			return source.Record{}, &RecordError{Code: "invalid_record", Line: n}
		}
		at, err := time.Parse(time.RFC3339Nano, row.Time)
		if err != nil {
			return source.Record{}, &RecordError{Code: "invalid_timestamp", Line: n}
		}
		role, kind := row.Role, row.Kind
		var parts []model.Part
		var author *model.Author
		switch row.Role {
		case "agent":
			// A side-conversation participant speaks only through message rows with a full author.
			if row.Kind != "message" {
				return source.Record{}, &RecordError{Code: "invalid_agent_kind", Line: n}
			}
			a, ok := sideAuthor(row.Data)
			if !ok {
				return source.Record{}, &RecordError{Code: "missing_author", Line: n}
			}
			role, kind, author = "assistant", "text", a
			parts = []model.Part{{Kind: "text", Text: row.Text}}
		case "owner", "aluna":
			if row.Kind == "message" {
				if row.Role == "owner" && row.TurnID == "" {
					return source.Record{}, &RecordError{Code: "missing_turn", Line: n}
				}
				// Nothing in a side conversation is the owner's own words.
				if row.Role == "owner" && st.state.Side {
					return source.Record{}, &RecordError{Code: "side_owner", Line: n}
				}
				// A side conversation's answer names its author, as a side agent's does.
				if row.Role == "aluna" && st.state.Side {
					a, ok := sideAuthor(row.Data)
					if !ok {
						return source.Record{}, &RecordError{Code: "missing_author", Line: n}
					}
					author = a
				}
				role = "user"
				if row.Role == "aluna" {
					role = "assistant"
				}
				kind = "text"
				parts = []model.Part{{Kind: "text", Text: row.Text}}
			} else {
				role = "system"
			}
		case "tool", "memory", "system":
		default:
			return source.Record{}, &RecordError{Code: "invalid_role", Line: n}
		}
		if role == "system" && row.Kind == "conversation_start" {
			var meta struct {
				Format, CWD string
				Kind        json.RawMessage `json:"conversation_kind"`
				Parent      struct {
					ConversationID string `json:"conversation_id"`
				}
			}
			if json.Unmarshal(row.Data, &meta) != nil || meta.Format != (Adapter{}).Version() {
				return source.Record{}, &RecordError{Code: "unsupported_format", Line: n}
			}
			// A missing key is the main journal; a present key must be exactly "side".
			var kind string
			if meta.Kind != nil && (json.Unmarshal(meta.Kind, &kind) != nil || kind != "side") {
				return source.Record{}, &RecordError{Code: "unknown_conversation_kind", Line: n}
			}
			st.state.Workspace = source.WorkspaceOf(meta.CWD)
			// Only the journal's opening row sets its kind: nothing precedes it in
			// the parent chain, which the saved position carries across continuation.
			if st.state.Previous == "" {
				st.state.Side = meta.Kind != nil
				if st.state.Side {
					if strings.TrimSpace(meta.Parent.ConversationID) == "" {
						return source.Record{}, &RecordError{Code: "missing_parent", Line: n}
					}
					st.state.Parent = SessionKey(meta.Parent.ConversationID)
				}
			}
		}
		key := SessionKey(row.ConversationID)
		event := source.Event{Key: row.EventID, ConversationKey: key, ParentKey: st.state.Previous, Ordinal: int64(n), Role: role, Kind: kind, OccurredAt: &at, SourceTime: source.RecordTime(&at), Parts: parts, Author: author, Raw: raw}
		st.pending = source.Record{Event: &event, File: file, Locator: loc}
		st.state.Previous = row.EventID
		return source.Record{File: file, Locator: loc, Conversation: &source.Conversation{Key: key, Title: row.ConversationID, ParentKey: st.state.Parent, Workspace: st.state.Workspace, ActiveLeafKey: row.EventID}}, nil
	}
}
