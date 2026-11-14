package answerexec

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSolVerifiedResultsBindsJournalMetadata(t *testing.T) {
	for _, field := range []string{"provider", "config_sha256", "request_sha256"} {
		t.Run(field, func(t *testing.T) {
			e := setup(t)
			if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(e.runDir, JournalName)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
			changed := false
			for i, line := range lines {
				var row map[string]any
				if err = json.Unmarshal(line, &row); err != nil {
					t.Fatal(err)
				}
				if _, ok := row[field]; ok && !changed {
					if field == "provider" {
						row[field] = "foreign-provider"
					} else {
						row[field] = strings.Repeat("0", 64)
					}
					lines[i], _ = json.Marshal(row)
					changed = true
				}
			}
			if !changed {
				t.Fatal("field absent")
			}
			if err = os.WriteFile(path, append(bytes.Join(lines, []byte{'\n'}), '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err = VerifiedResults(e.opts); err == nil {
				t.Fatal("foreign journal metadata accepted")
			}
		})
	}
}

func TestSolBackoffIsPartOfRunIdentity(t *testing.T) {
	e := setup(t)
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	o := e.opts
	o.Backoff = []time.Duration{17 * time.Second}
	if _, err := VerifiedResults(o); err == nil {
		t.Fatal("changed retry policy accepted under old run identity")
	}
}
