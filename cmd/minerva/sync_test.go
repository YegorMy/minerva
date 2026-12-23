package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestSyncOnceCLIRejectsExportAndSkipsIdenticalCodex(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	path := filepath.Join(root, "rollout.jsonl")
	if err := os.WriteFile(path, []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"session\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(provider string) (model.ImportReceipt, error) {
		t.Helper()
		var out, stderr bytes.Buffer
		err := execute([]string{"--data", data, "sync", "once", "--provider", provider, "--path", path, "--space", "s", "--origin", "test", "--progress", "never"}, &out, &stderr)
		var receipt model.ImportReceipt
		if err == nil {
			err = json.Unmarshal(out.Bytes(), &receipt)
		}
		if stderr.Len() != 0 {
			t.Fatal("unexpected progress")
		}
		return receipt, err
	}
	if _, err := run("chatgpt"); err == nil {
		t.Fatal("accepted an unsupported sync provider")
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatal("invalid invocation opened store")
	}
	for _, status := range []string{"completed", "unchanged"} {
		if r, err := run("codex"); err != nil || r.Status != status {
			t.Fatalf("expected %s got %+v: %v", status, r, err)
		}
	}
}
