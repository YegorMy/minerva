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

	"aluna/minerva/source"
)

func TestJournalRejectsInvalidVoices(t *testing.T) {
	const id = "20261207-101510-c3d4"
	start := `{"conversation_id":"` + id + `","event_id":"e000001","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo","conversation_kind":"side"}}`
	row := `{"conversation_id":"` + id + `","event_id":"e000002","turn_id":"t0001","role":"%s","kind":"%s","time":"2026-12-07T10:15:11Z","text":"privateecho"%s}`
	full := `,"data":{"author":{"participant":"critic","engine":"codex","model":"gpt-6.2-sol"}}`
	for _, tt := range []struct{ name, role, kind, data, code string }{
		{"agent without author", "agent", "message", ``, "missing_author"},
		{"agent with empty author", "agent", "message", `,"data":{"author":{}}`, "missing_author"},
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
