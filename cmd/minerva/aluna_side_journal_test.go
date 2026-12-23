package main

import (
	"encoding/json"
	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Synthetic copies of the two STYK-B samples: an old main journal and a side
// discussion with two agent voices.
const (
	alunaMainID     = "20261207-101500-a1b2"
	alunaMainSample = `{"conversation_id":"20261207-101500-a1b2","event_id":"e000001","turn_id":"","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:00.000Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo"}}
{"conversation_id":"20261207-101500-a1b2","event_id":"e000002","turn_id":"t0001","role":"owner","kind":"message","time":"2026-12-07T10:15:05.000Z","text":"Посмотри план и отдай на прожарку"}
{"conversation_id":"20261207-101500-a1b2","event_id":"e000003","turn_id":"t0001","role":"aluna","kind":"message","time":"2026-12-07T10:15:20.000Z","text":"Отдала, вот итог."}
{"conversation_id":"20261207-101500-a1b2","event_id":"e000004","turn_id":"t0001","role":"system","kind":"turn_completed","time":"2026-12-07T10:15:21.000Z"}
`
	alunaSideID     = "20261207-101510-c3d4"
	alunaSideSample = `{"conversation_id":"20261207-101510-c3d4","event_id":"e000001","turn_id":"","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10.000Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo","conversation_kind":"side","parent":{"conversation_id":"20261207-101500-a1b2","turn_id":"t0001"},"discussion_id":"d-20261207-101510-c3d4"}}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000002","turn_id":"","role":"system","kind":"semaphore","time":"2026-12-07T10:15:10.100Z","data":{"discussion_id":"d-20261207-101510-c3d4","event":"opened","input":{"text":"План: сделать X через Y. Посылка: Z уже есть."}}}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000003","turn_id":"t0001","role":"system","kind":"side_turn","time":"2026-12-07T10:15:10.200Z","data":{"move":1,"participant":"author"}}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000004","turn_id":"t0001","role":"agent","kind":"message","time":"2026-12-07T10:15:10.300Z","text":"План: сделать X через Y. Посылка: Z уже есть.","data":{"author":{"participant":"author","engine":"claude","model":"claude-fable-5-2"}}}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000005","turn_id":"t0001","role":"system","kind":"turn_completed","time":"2026-12-07T10:15:10.400Z"}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000006","turn_id":"t0002","role":"system","kind":"side_turn","time":"2026-12-07T10:15:10.500Z","data":{"move":2,"participant":"critic"}}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000007","turn_id":"t0002","role":"agent","kind":"message","time":"2026-12-07T10:15:40.000Z","text":"1. Посылка Z неверна: Z нет. Решение: сначала сделать Z.","data":{"author":{"participant":"critic","engine":"codex","model":"gpt-6.2-sol"}}}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000008","turn_id":"t0002","role":"system","kind":"turn_completed","time":"2026-12-07T10:15:40.100Z"}
`
)

// A full import and an import continued from saved cursors give the same
// search and source_around output; only the side journal's agent rows carry an
// author, and an owner row appended to a side journal is refused.
func TestAlunaSideJournalAuthor(t *testing.T) {
	importAluna := func(e *evEnv, sessions string, cmd ...string) model.ImportReceipt {
		t.Helper()
		raw, _, err := e.run(append(cmd, "--provider", "aluna", "--path", sessions, "--origin", "mac", "--space", "personal", "--progress", "never")...)
		var r model.ImportReceipt
		if err != nil || json.Unmarshal([]byte(raw), &r) != nil {
			t.Fatal(cmd, err, raw)
		}
		return r
	}
	write := func(dir, id, text string) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, id+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(text)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	split := func(sample string, n int) (string, string) {
		lines := strings.SplitAfter(sample, "\n")
		return strings.Join(lines[:n], ""), strings.Join(lines[n:], "")
	}

	full := newEvEnv(t)
	fullDir := t.TempDir()
	write(fullDir, alunaMainID, alunaMainSample)
	write(fullDir, alunaSideID, alunaSideSample)
	if r := importAluna(full, fullDir, "import"); r.Created != 12 {
		t.Fatal(r)
	}

	tail := newEvEnv(t)
	tailDir := t.TempDir()
	mainHead, mainRest := split(alunaMainSample, 2)
	sideHead, sideRest := split(alunaSideSample, 4)
	write(tailDir, alunaMainID, mainHead)
	write(tailDir, alunaSideID, sideHead)
	if r := importAluna(tail, tailDir, "sync", "once"); r.Created != 6 {
		t.Fatal(r)
	}
	write(tailDir, alunaMainID, mainRest)
	write(tailDir, alunaSideID, sideRest)
	if r := importAluna(tail, tailDir, "sync", "once"); r.Created != 6 || r.Files.Appended != 2 {
		t.Fatalf("%+v %+v", r, *r.Files)
	}

	want := alunaVoices(t, full)
	if got := alunaVoices(t, tail); got != want {
		t.Fatalf("continued import differs:\n%s\nfull:\n%s", got, want)
	}
	critic := `"author":{"participant":"critic","engine":"codex","model":"gpt-6.2-sol"}`
	if strings.Count(want, critic) != 2 || strings.Count(want, `"author"`) != 2 {
		t.Fatal(want)
	}

	// The old main journal still continues with owner words; a side journal never does.
	write(tailDir, alunaMainID, `{"conversation_id":"20261207-101500-a1b2","event_id":"e000005","turn_id":"t0002","role":"owner","kind":"message","time":"2026-12-07T10:16:00.000Z","text":"Спасибо"}`+"\n")
	if r := importAluna(tail, tailDir, "sync", "once"); r.Created != 1 {
		t.Fatal(r)
	}
	write(tailDir, alunaSideID, `{"conversation_id":"20261207-101510-c3d4","event_id":"e000009","turn_id":"t0003","role":"owner","kind":"message","time":"2026-12-07T10:16:00.000Z","text":"privateecho"}`+"\n")
	out, errOut, err := tail.run("sync", "once", "--provider", "aluna", "--path", tailDir, "--origin", "mac", "--space", "personal", "--progress", "never")
	if err == nil || !strings.Contains(err.Error()+errOut, "side_owner at line 9") || strings.Contains(out+errOut+err.Error(), "privateecho") {
		t.Fatal(out, errOut, err)
	}
}

// alunaVoices renders source_search hits and their source_around messages for
// the critic's reply and the old journal's Aluna reply.
func alunaVoices(t *testing.T, e *evEnv) string {
	t.Helper()
	blobs, err := blobfs.New(filepath.Join(e.data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(t.Context(), e.data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	auth := model.Auth{Principal: "owner", Owner: true}
	var b strings.Builder
	for _, term := range []string{"неверна", "Отдала"} {
		page, err := repo.Search(t.Context(), auth, model.SearchQuery{SpaceID: "personal", Provider: "aluna", Text: term, Tier: "short"})
		if err != nil || len(page.Results) != 1 || page.Results[0].Role != "assistant" {
			t.Fatal(term, page, err)
		}
		around, err := repo.SourceAround(t.Context(), auth, model.SourceAroundRequest{Ref: page.Results[0].Ref})
		if err != nil {
			t.Fatal(term, err)
		}
		opened := -1
		for i, m := range around.Items {
			if m.Ref == page.Results[0].Ref {
				opened = i
			}
		}
		if opened < 0 {
			t.Fatal(term, around)
		}
		for _, v := range []any{page.Results[0], around.Items[opened]} {
			j, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(append(j, '\n'))
		}
	}
	return b.String()
}

// A bare repeated conversation_start does not turn a side journal into a main
// one: the owner row after it is refused both in a full import and in a tail
// appended after a saved cursor.
func TestAlunaSideJournalRepeatedStart(t *testing.T) {
	head := strings.SplitAfter(alunaSideSample, "\n")[0] +
		`{"conversation_id":"20261207-101510-c3d4","event_id":"e000002","turn_id":"","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:11.000Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo"}}` + "\n"
	owner := `{"conversation_id":"20261207-101510-c3d4","event_id":"e000003","turn_id":"t0001","role":"owner","kind":"message","time":"2026-12-07T10:15:12.000Z","text":"privateecho"}` + "\n"
	path := func(dir string) string { return filepath.Join(dir, alunaSideID+".jsonl") }
	refused := func(e *evEnv, dir string, cmd ...string) {
		t.Helper()
		out, errOut, err := e.run(append(cmd, "--provider", "aluna", "--path", dir, "--origin", "mac", "--space", "personal", "--progress", "never")...)
		if err == nil || !strings.Contains(err.Error()+errOut, "side_owner at line 3") || strings.Contains(out+errOut+err.Error(), "privateecho") {
			t.Fatal(cmd, out, errOut, err)
		}
	}

	fullDir := t.TempDir()
	if err := os.WriteFile(path(fullDir), []byte(head+owner), 0600); err != nil {
		t.Fatal(err)
	}
	refused(newEvEnv(t), fullDir, "import")

	tail := newEvEnv(t)
	tailDir := t.TempDir()
	if err := os.WriteFile(path(tailDir), []byte(head), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _, err := tail.run("sync", "once", "--provider", "aluna", "--path", tailDir, "--origin", "mac", "--space", "personal", "--progress", "never")
	var r model.ImportReceipt
	if err != nil || json.Unmarshal([]byte(raw), &r) != nil || r.Created != 2 {
		t.Fatal(err, raw)
	}
	if err := os.WriteFile(path(tailDir), []byte(head+owner), 0600); err != nil {
		t.Fatal(err)
	}
	refused(tail, tailDir, "sync", "once")
}

// A side journal names its parent conversation: the link holds when the side
// journal is imported before its parent, after the parent arrives, and after a
// tail continued from the saved cursor; the main journal has no parent.
func TestAlunaSideJournalParent(t *testing.T) {
	e := newEvEnv(t)
	dir := t.TempDir()
	write := func(id, text string) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, id+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(text)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	sync := func() model.ImportReceipt {
		t.Helper()
		raw, _, err := e.run("sync", "once", "--provider", "aluna", "--path", dir, "--origin", "mac", "--space", "personal", "--progress", "never")
		var r model.ImportReceipt
		if err != nil || json.Unmarshal([]byte(raw), &r) != nil {
			t.Fatal(err, raw)
		}
		return r
	}
	id := func(conv string) string {
		return app.ConversationID("personal", "aluna", "mac", aluna.SessionKey(conv))
	}
	parentOf := func(conv string) string {
		t.Helper()
		blobs, err := blobfs.New(filepath.Join(e.data, "blobs"))
		if err != nil {
			t.Fatal(err)
		}
		repo, err := sqlite.Open(t.Context(), e.data, blobs)
		if err != nil {
			t.Fatal(err)
		}
		defer repo.Close()
		c, err := repo.OpenConversation(t.Context(), model.Auth{Principal: "owner", Owner: true}, id(conv))
		if err != nil {
			t.Fatal(conv, err)
		}
		return c.ParentID
	}
	lines := strings.SplitAfter(alunaSideSample, "\n")
	write(alunaSideID, strings.Join(lines[:4], ""))
	if r := sync(); r.Created != 4 || parentOf(alunaSideID) != id(alunaMainID) {
		t.Fatal(r, parentOf(alunaSideID))
	}
	write(alunaMainID, alunaMainSample)
	if r := sync(); r.Created != 4 || parentOf(alunaSideID) != id(alunaMainID) || parentOf(alunaMainID) != "" {
		t.Fatal(r, parentOf(alunaSideID), parentOf(alunaMainID))
	}
	write(alunaSideID, strings.Join(lines[4:], ""))
	if r := sync(); r.Created != 4 || r.Files.Appended != 1 || parentOf(alunaSideID) != id(alunaMainID) {
		t.Fatal(r, parentOf(alunaSideID))
	}
}

// A side conversation's own answer is searchable with its author, as a side
// agent's message is.
func TestAlunaSideAnswerAuthor(t *testing.T) {
	e := newEvEnv(t)
	dir := t.TempDir()
	side := `{"conversation_id":"20261207-101510-c3d4","event_id":"e000001","turn_id":"","role":"system","kind":"conversation_start","time":"2026-12-07T10:15:10.000Z","data":{"format":"aluna-journal/1","cwd":"/tmp/demo","conversation_kind":"side","parent":{"conversation_id":"20261207-101500-a1b2","turn_id":"t0001"}}}
{"conversation_id":"20261207-101510-c3d4","event_id":"e000002","turn_id":"t0001","role":"aluna","kind":"message","time":"2026-12-07T10:15:20.000Z","text":"Ответ ребёнка снова.","data":{"author":{"participant":"supplemental","engine":"claude","model":"claude-haiku-5-5"}}}
`
	if err := os.WriteFile(filepath.Join(dir, "20261207-101510-c3d4.jsonl"), []byte(side), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.run("import", "--provider", "aluna", "--path", dir, "--origin", "mac", "--space", "personal", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(e.data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(t.Context(), e.data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	auth := model.Auth{Principal: "owner", Owner: true}
	page, err := repo.Search(t.Context(), auth, model.SearchQuery{SpaceID: "personal", Provider: "aluna", Text: "снова", Tier: "short"})
	if err != nil || len(page.Results) != 1 || page.Results[0].Role != "assistant" {
		t.Fatal(page, err)
	}
	j, err := json.Marshal(page.Results[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(j), `"participant":"supplemental"`) || !strings.Contains(string(j), `"model":"claude-haiku-5-5"`) {
		t.Fatal(string(j))
	}
}
