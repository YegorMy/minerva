package hivedocs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// write_index.py records the content sha of each Write (latest time per sha) and only a time hint
// for Edit. Synthetic transcript; timestamps are real times of writing.
func TestWriteIndexPyRecordsWriteContentSHA(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	doc := filepath.Join(dir, "ws", "PRD.md")
	line := func(ts, name string, in map[string]any) string {
		b, _ := json.Marshal(map[string]any{"type": "assistant", "timestamp": ts,
			"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "name": name, "input": in}}}})
		return string(b) + "\n"
	}
	content := "synthetic body\n"
	sess := line("2026-11-12T20:00:00Z", "Write", map[string]any{"file_path": doc, "content": content}) +
		line("2026-11-12T20:30:00Z", "Edit", map[string]any{"file_path": doc, "old_string": "a", "new_string": "b"}) +
		line("2026-11-12T21:00:00Z", "Write", map[string]any{"file_path": doc, "content": content})
	src := filepath.Join(dir, "s.jsonl")
	if err := os.WriteFile(src, []byte(sess), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "idx.json")
	if b, err := exec.Command("python3", "-I", "write_index.py", out, "--under", filepath.Join(dir, "ws"), src).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	idx, err := readIndex(out)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(content))
	e := idx[doc]
	if e.FirstWrite != "2026-11-12T20:00:00Z" || e.LastWrite != "2026-11-12T21:00:00Z" || len(e.WriteSHAs) != 1 || e.WriteSHAs[hex.EncodeToString(h[:])] != "2026-11-12T21:00:00Z" {
		t.Fatalf("entry: %+v", e)
	}
}
