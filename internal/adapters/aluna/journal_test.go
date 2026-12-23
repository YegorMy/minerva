package aluna

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/source"
)

func TestJournalRejectsInvalidVoices(t *testing.T) {
	const id = "20261207-101510-c3d4"
	start := `{"conversation_id":"` + id + `","event_id":"e000001","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo","conversation_kind":"side","parent":{"conversation_id":"20261207-101500-a1b2","turn_id":"t0001"}}}`
	row := `{"conversation_id":"` + id + `","event_id":"e000002","turn_id":"t0001","role":"%s","kind":"%s","time":"2026-12-07T10:15:11Z","text":"privateecho"%s}`
	full := `,"data":{"author":{"participant":"critic","engine":"codex","model":"gpt-6.2-sol"}}`
	for _, tt := range []struct{ name, role, kind, data, code string }{
		{"agent without author", "agent", "message", ``, "missing_author"},
		{"agent with empty author", "agent", "message", `,"data":{"author":{}}`, "missing_author"},
		{"agent with blank participant", "agent", "message", `,"data":{"author":{"participant":"   ","engine":"codex","model":"gpt-6.2-sol"}}`, "missing_author"},
		{"agent without model", "agent", "message", `,"data":{"author":{"participant":"critic","engine":"codex"}}`, "missing_author"},
		{"agent other kind", "agent", "tool_call", full, "invalid_agent_kind"},
		{"owner in side journal", "owner", "message", ``, "side_owner"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			text := start + "\n" + fmt.Sprintf(row, tt.role, tt.kind, tt.data) + "\n"
			if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			st, err := New().Open(context.Background(), source.Snapshot{Root: root, Fingerprint: "x", Files: []source.File{{Path: id + ".jsonl"}}}, source.Checkpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			for {
				_, err = st.Next(context.Background())
				if err != nil {
					break
				}
			}
			var re *RecordError
			if err == io.EOF || !errors.As(err, &re) || re.Code != tt.code || re.Line != 2 || strings.Contains(err.Error(), "privateecho") {
				t.Fatal(err)
			}
		})
	}
}

// The opening conversation_start fixes the journal's kind; a repeated header
// keeps it, and an unknown kind is refused wherever it appears.
func TestJournalKindFromOpeningRow(t *testing.T) {
	const id = "20261207-101510-c3d4"
	start := `{"conversation_id":"` + id + `","event_id":"e%06d","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo"%s}}`
	owner := `{"conversation_id":"` + id + `","event_id":"e%06d","turn_id":"t0001","role":"owner","kind":"message","time":"2026-12-07T10:15:11Z","text":"privateecho"}`
	side, future := `,"conversation_kind":"side","parent":{"conversation_id":"20261207-101500-a1b2"}`, `,"conversation_kind":"future"`
	for _, tt := range []struct {
		name  string
		kinds []string
		code  string
		line  int
	}{
		{"unknown opening kind", []string{future}, "unknown_conversation_kind", 1},
		{"unknown repeated kind", []string{side, future}, "unknown_conversation_kind", 2},
		{"null opening kind", []string{`,"conversation_kind":null`}, "unknown_conversation_kind", 1},
		{"null repeated kind", []string{side, `,"conversation_kind":null`}, "unknown_conversation_kind", 2},
		{"side kept by bare repeat", []string{side, ""}, "side_owner", 3},
		{"main kept by bare repeat", []string{"", ""}, "", 0},
		{"main kept by side repeat", []string{"", side}, "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var text string
			for i, k := range tt.kinds {
				text += fmt.Sprintf(start, i+1, k) + "\n"
			}
			text += fmt.Sprintf(owner, len(tt.kinds)+1) + "\n"
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			st, err := New().Open(context.Background(), source.Snapshot{Root: root, Fingerprint: "x", Files: []source.File{{Path: id + ".jsonl"}}}, source.Checkpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			var users int
			for {
				var r source.Record
				r, err = st.Next(context.Background())
				if err != nil {
					break
				}
				if r.Event != nil && r.Event.Role == "user" {
					users++
				}
			}
			if tt.code == "" {
				pos, perr := st.(source.JSONLStream).JSONLPosition()
				if err != io.EOF || users != 1 || perr != nil || strings.Contains(string(pos.State), "Side") {
					t.Fatal(err, users, perr, string(pos.State))
				}
				return
			}
			var re *RecordError
			if users != 0 || !errors.As(err, &re) || re.Code != tt.code || re.Line != tt.line || strings.Contains(err.Error(), "privateecho") {
				t.Fatal(users, err)
			}
		})
	}
}

// A side journal's opening row must name its parent conversation; the refusal
// names only the code and the line.
func TestJournalSideNeedsParent(t *testing.T) {
	const id = "20261207-101510-c3d4"
	start := `{"conversation_id":"` + id + `","event_id":"e000001","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10Z","data":{"format":"aluna-journal/1","cwd":"/tmp/privateecho","conversation_kind":"side"%s}}`
	for _, tt := range []struct{ name, parent string }{
		{"no parent", ``},
		{"empty parent id", `,"parent":{"conversation_id":"","turn_id":"t0001"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(fmt.Sprintf(start, tt.parent)+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			st, err := New().Open(context.Background(), source.Snapshot{Root: root, Fingerprint: "x", Files: []source.File{{Path: id + ".jsonl"}}}, source.Checkpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			_, err = st.Next(context.Background())
			var re *RecordError
			if !errors.As(err, &re) || re.Code != "missing_parent" || re.Line != 1 || strings.Contains(err.Error(), "privateecho") {
				t.Fatal(err)
			}
		})
	}
}

// A side conversation's answer carries its author like a side agent's does;
// the main journal's aluna message reads with no author at all.
func TestJournalSideAluna(t *testing.T) {
	const id = "20261207-101510-c3d4"
	start := `{"conversation_id":"` + id + `","event_id":"e000001","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo"%s}}`
	side := `,"conversation_kind":"side","parent":{"conversation_id":"20261207-101500-a1b2"}`
	row := `{"conversation_id":"` + id + `","event_id":"e000002","turn_id":"t0001","role":"aluna","kind":"message","time":"2026-12-07T10:15:11Z","text":"privateecho"%s}`
	full := `{"author":{"participant":"aluna","engine":"claude","model":"claude-haiku-5-5"}}`
	for _, tt := range []struct {
		name, head, data string
		code             string
		author           bool
	}{
		{"side without author", side, ``, "missing_author", false},
		{"side with empty author", side, `,"data":{"author":{}}`, "missing_author", false},
		{"side with blank participant", side, `,"data":{"author":{"participant":" ","engine":"claude","model":"claude-haiku-5-5"}}`, "missing_author", false},
		{"side without model", side, `,"data":{"author":{"participant":"aluna","engine":"claude"}}`, "missing_author", false},
		{"side with author", side, `,"data":` + full, "", true},
		{"side partial with author", side, `,"data":{"partial":true,"author":{"participant":"aluna","engine":"claude","model":"claude-haiku-5-5"}}`, "", true},
		{"main without author", ``, ``, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			text := fmt.Sprintf(start, tt.head) + "\n" + fmt.Sprintf(row, tt.data) + "\n"
			if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			st, err := New().Open(context.Background(), source.Snapshot{Root: root, Fingerprint: "x", Files: []source.File{{Path: id + ".jsonl"}}}, source.Checkpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			var got *source.Event
			for {
				var r source.Record
				r, err = st.Next(context.Background())
				if err != nil {
					break
				}
				if r.Event != nil && r.Event.Key == "e000002" {
					got = r.Event
				}
			}
			if tt.code != "" {
				var re *RecordError
				if got != nil || !errors.As(err, &re) || re.Code != tt.code || re.Line != 2 || strings.Contains(err.Error(), "privateecho") {
					t.Fatal(err)
				}
				return
			}
			if err != io.EOF || got == nil || got.Role != "assistant" || (got.Author != nil) != tt.author {
				t.Fatal(err, got)
			}
			if tt.author && (got.Author.Participant != "aluna" || got.Author.Model != "claude-haiku-5-5") {
				t.Fatal(got.Author)
			}
		})
	}
}

// Old side journals wrote the agent role for their answers; both voices of
// such a journal still read with their authors.
func TestJournalSideAgentRowsKeepAuthor(t *testing.T) {
	const id = "20261207-101510-c3d4"
	text := `{"conversation_id":"` + id + `","event_id":"e000001","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo","conversation_kind":"side","parent":{"conversation_id":"20261207-101500-a1b2"}}}` + "\n" +
		`{"conversation_id":"` + id + `","event_id":"e000002","turn_id":"t0001","role":"agent","kind":"message","time":"2026-12-07T10:15:11Z","text":"privateecho","data":{"author":{"participant":"critic","engine":"codex","model":"gpt-6.2-sol"}}}` + "\n" +
		`{"conversation_id":"` + id + `","event_id":"e000003","turn_id":"t0001","role":"aluna","kind":"message","time":"2026-12-07T10:15:12Z","text":"privateecho","data":{"author":{"participant":"aluna","engine":"claude","model":"claude-haiku-5-5"}}}` + "\n"
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := New().Open(context.Background(), source.Snapshot{Root: root, Fingerprint: "x", Files: []source.File{{Path: id + ".jsonl"}}}, source.Checkpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	authors := map[string]string{}
	for {
		r, err := st.Next(context.Background())
		if err != nil {
			if err != io.EOF {
				t.Fatal(err)
			}
			break
		}
		if r.Event != nil && r.Event.Author != nil {
			authors[r.Event.Key] = r.Event.Author.Participant
		}
	}
	if authors["e000002"] != "critic" || authors["e000003"] != "aluna" {
		t.Fatal(authors)
	}
}
