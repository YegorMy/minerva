package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAlunaJournalAppendRecoveryAndRecall(t *testing.T) {
	ctx := t.Context()
	e := newEvEnv(t)
	sessions := t.TempDir()
	const id = "20261119-192800-a1b2"
	file := filepath.Join(sessions, id+".jsonl")
	appendText := func(text string) {
		t.Helper()
		f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(text)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	line := func(n int, role, kind, body string) string {
		row := map[string]any{"conversation_id": id, "event_id": fmt.Sprintf("e%06d", n), "turn_id": "t0001", "role": role, "kind": kind, "time": "2026-11-19T19:28:00.120Z", "text": body}
		if kind == "conversation_start" {
			row["data"] = map[string]string{"format": "aluna-journal/1", "cwd": "/synthetic"}
		}
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	run := func(cmd ...string) model.ImportReceipt {
		t.Helper()
		args := append(cmd, "--provider", "aluna", "--path", sessions, "--origin", "mac", "--space", "personal", "--progress", "never")
		raw, _, err := e.run(args...)
		var receipt model.ImportReceipt
		if err != nil || json.Unmarshal([]byte(raw), &receipt) != nil {
			t.Fatal(args, err, raw)
		}
		return receipt
	}
	appendText(line(1, "system", "conversation_start", ""))
	if r := run("import"); r.Status != "empty" || r.Created != 0 {
		t.Fatal(r)
	}
	appendText("\n" + line(2, "owner", "message", "Remember the kingfisher") + "\n" + line(3, "memory", "recall", "privateecho") + "\n" + line(4, "tool", "result", "privateecho") + "\n" + line(5, "aluna", "message", "The kingfisher is blue"))
	if r := run("sync", "once"); r.Created != 4 {
		t.Fatal(r)
	}
	// Each CLI invocation reopens the store. A valid JSON value is pending until its LF.
	if r := run("sync", "once"); r.Created != 0 || r.Revised != 0 {
		t.Fatal(r)
	}
	appendText("\n" + `{"conversation_id":`)
	if r := run("sync", "once"); r.Created != 1 || r.Files.Appended != 1 {
		t.Fatal(r)
	}
	// On restart the writer closes the damaged line, writes a marker, and keeps numbering.
	appendText("\n" + line(7, "system", "torn_line", "") + "\n" + line(8, "system", "window_start", "privateecho") + "\n")
	if r := run("sync", "once"); r.Created != 2 || r.Files.Appended != 1 || r.Warnings != 1 {
		t.Fatal(r)
	}
	if r := run("import"); r.Created != 0 || r.Revised != 0 || r.Unchanged != 7 {
		t.Fatal(r)
	}
	// An identically numbered event in a second conversation has an independent identity.
	const other = "20261119-192900-cafe"
	if err := os.WriteFile(filepath.Join(sessions, other+".jsonl"), []byte(strings.Replace(line(1, "owner", "message", "other conversation"), id, other, 1)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if r := run("sync", "once"); r.Created != 1 {
		t.Fatal(r)
	}
	var cid string
	var refs []model.SourceRef
	t.Run("owner socket", func(t *testing.T) {
		svc, _ := startTestOwner(t, e, nil, nil)
		host, err := ownerclient.Open(t.Context(), e.data)
		if err != nil {
			t.Fatal(err)
		}
		defer host.Close()
		auth := model.Auth{Principal: "owner", Owner: true, Writable: true}
		for _, event := range []string{"e000002", "e000005"} {
			ref, err := host.LookupJournalEvent(t.Context(), "personal", "mac", id, event)
			if err != nil || ref.Revision != 1 {
				t.Fatal(event, ref, err)
			}
			refs = append(refs, ref)
		}
		if _, err := host.LookupJournalEvent(t.Context(), "personal", "mac", id, "e000006"); !errors.Is(err, model.ErrNotFound) {
			t.Fatal(err)
		}
		src, err := svc.OpenSource(t.Context(), auth, refs[1])
		if err != nil || src.Role != "assistant" || src.Parts[0].Text != "The kingfisher is blue" || src.Ordinal != 5 || src.OccurredAt == nil {
			t.Fatal(src, err)
		}
		cid = src.ConversationID
		label, err := svc.WriteOwnerContext(t.Context(), auth, model.ContextWrite{SpaceID: "personal", Name: "Birds", Action: "create"})
		if err != nil {
			t.Fatal(err)
		}
		m, err := host.WriteOwnerMark(t.Context(), model.MarkWrite{SpaceID: "personal", ContextID: label.ID, Action: "attach", SessionID: id, Evidence: &refs[0]})
		if err != nil || m.Author != "agent/"+id {
			t.Fatal(m, err)
		}
		page, err := host.ContextOverview(t.Context(), model.ContextOverviewRequest{SpaceID: "personal", Origin: "mac", Provider: "aluna", SessionID: id})
		if err != nil || len(page.Contexts) != 1 || page.Contexts[0].Context.ID != label.ID || page.ConversationID != cid {
			t.Fatal(page, err)
		}
		for _, tt := range []struct {
			term string
			want int
		}{{"privateecho", 0}, {"kingfisher", 2}} {
			page, err := svc.SearchSources(t.Context(), auth, model.SearchQuery{SpaceID: "personal", Provider: "aluna", Text: tt.term, Tier: "short"})
			if err != nil || len(page.Results) != tt.want {
				t.Fatal(tt, page, err)
			}
		}
	})
	if t.Failed() {
		return
	}
	blobs, err := blobfs.New(filepath.Join(e.data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(ctx, e.data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	m, status, err := repo.ReadManifest(ctx, model.Auth{Principal: "owner", Owner: true}, "personal", cid)
	if err != nil || status != model.ReadOK || len(m.Parts) != 2 || m.Parts[0].EventID != refs[0].EventID || m.Parts[1].EventID != refs[1].EventID {
		t.Fatal(m.Parts, status, err)
	}
}
