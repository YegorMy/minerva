package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func cardMCP(t *testing.T, f *taskFixture, name string, args any, wantError bool, out any) {
	t.Helper()
	r, err := f.client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || r.IsError != wantError || len(r.Content) != 1 {
		t.Fatalf("%s: %+v %v", name, r, err)
	}
	content := r.Content[0].(*mcp.TextContent).Text
	raw, err := json.Marshal(r.StructuredContent)
	var a, b map[string]any
	if err != nil || json.Unmarshal(raw, &a) != nil || json.Unmarshal([]byte(content), &b) != nil || !reflect.DeepEqual(a, b) || a == nil {
		t.Fatalf("%s: text %s, structured %s", name, content, raw)
	}
	if err = json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
}

func TestCardMCPRevisionsDuplicatesAndMerge(t *testing.T) {
	f := newTaskFixture(t)
	f.client = namedNoteClient(t, f.env, "aluna")
	src := model.CardBasis{TaskSourceChoice: *exactTaskSource(f.citation)}
	src.Span = &f.citation.Span
	src.Quote = f.citation.Quote
	w := model.CardWrite{SpaceID: "personal", SessionID: "one", RequestID: "first", Action: "publish", Kind: "person", Title: "Сергей", Sources: []model.CardBasis{src}, Aliases: []string{"Серёжа"}}
	var a, b, updated model.CardReceipt
	cardMCP(t, f, "card_write", w, false, &a)
	if a.Operation != "card_write" || a.Outcome != "created" || a.Card.ID == "" || a.Card.Revision != 1 || a.Card.Kind != "person" || a.Card.Title != "Сергей" {
		t.Fatal(a)
	}
	homonym := w
	homonym.RequestID = "second"
	homonym.Title = "Сергею"
	homonym.Aliases = nil
	var conflict struct {
		Error      string
		Candidates []model.CardCandidate
	}
	cardMCP(t, f, "card_write", homonym, true, &conflict)
	if conflict.Error != "conflict" || len(conflict.Candidates) != 1 || conflict.Candidates[0].ID != a.Card.ID || conflict.Candidates[0].Title != w.Title || conflict.Candidates[0].Revision != 1 {
		t.Fatal(conflict)
	}
	homonym.DistinctFrom = []string{a.Card.ID}
	f.call("card_write", homonym, &b)
	edit := w
	edit.ID = a.Card.ID
	edit.ExpectedRevision = 1
	edit.RequestID = "edit"
	edit.Title = "Сергей С."
	edit.Lines = []model.CardLine[model.CardBasis]{{Text: "утвердил план", Sources: w.Sources}}
	f.call("card_write", edit, &updated)
	var replay model.CardReceipt
	f.call("card_write", w, &replay)
	if updated.Outcome != "updated" || updated.Card.Revision != 2 || replay.Outcome != "replayed" || replay.Card != a.Card {
		t.Fatal(updated, replay)
	}
	changed := w
	changed.Title = "другой"
	if msg := f.call("card_write", changed, nil); !strings.HasPrefix(msg, "request_reused:") {
		t.Fatal("changed retry")
	}
	edit.RequestID = "stale"
	if f.call("card_write", edit, nil) != "conflict" {
		t.Fatal("stale write")
	}
	f.client = namedNoteClient(t, f.env, "other")
	edit.ExpectedRevision = 2
	f.call("card_write", edit, nil)
	f.client = namedNoteClient(t, f.env, "aluna")
	var m model.CardReceipt
	f.call("card_write", model.CardWrite{SpaceID: w.SpaceID, SessionID: "s", RequestID: "merge", Action: "merge", ID: b.Card.ID, ExpectedRevision: 1, TargetID: a.Card.ID, TargetExpectedRevision: 2}, &m)
	q := model.CardLookup{SpaceID: w.SpaceID, ID: b.Card.ID}
	var read model.CardReadResult
	cardMCP(t, f, "card_read", cardReadParams{CardLookup: q, Quotes: true}, false, &read)
	if m.Outcome != "merged" || m.Card.ID != a.Card.ID || read.Card != m.Card || read.Operation != "card_read" || read.Card.Revision != 3 || read.Detail.Sources[0].Quote != f.citation.Quote || len(read.Detail.Sources) != 1 {
		t.Fatal(m, read)
	}
	q.Revision = 1
	f.call("card_read", q, &read)
	if read.Card != b.Card {
		t.Fatal(read)
	}
	var retired model.CardReceipt
	f.call("card_write", model.CardWrite{SpaceID: w.SpaceID, SessionID: "s", RequestID: "retire", Action: "retire", ID: a.Card.ID, ExpectedRevision: 3}, &retired)
	if retired.Outcome != "retired" || retired.Card.ID != a.Card.ID {
		t.Fatal(retired)
	}

}

func TestCardMCPTurnImportAndDeletion(t *testing.T) {
	f := newTaskFixture(t)
	path := filepath.Join(t.TempDir(), turnConversation+".turn.json")
	f.client = testNoteClient(t, mcpOwner{data: f.env.data, agent: "aluna", timeout: 5 * time.Second, turnFile: path}, "personal")
	writeTurnFixture(t, path, wakeTurnFixture)
	w := model.CardWrite{SpaceID: "personal", Action: "publish", SessionID: turnConversation, RequestID: "person", Kind: "person", Title: "Денис", Sources: []model.CardBasis{{TaskSourceChoice: model.TaskSourceChoice{Kind: "owner_turn", Quote: "вышел на работу"}}}}
	if msg := f.call("card_write", w, nil); !strings.Contains(msg, "owner_message_absent") {
		t.Fatal(msg)
	}
	writeTurnFixture(t, path, strings.Replace(ownerTurnFixture, "e000131", "e000002", 1))
	var c model.CardReceipt
	f.call("card_write", w, &c)
	q := model.CardLookup{SpaceID: w.SpaceID, ID: c.Card.ID}
	var read model.CardReadResult
	f.call("card_read", cardReadParams{CardLookup: q, Quotes: true}, &read)
	if len(read.Detail.Sources) != 1 || read.Detail.Sources[0].State != "pending" || read.Detail.Sources[0].Quote != "" || read.Detail.Lines == nil || read.Detail.Links == nil || read.Detail.Aliases == nil {
		t.Fatal(read)
	}
	event := w
	event.RequestID = "event"
	event.Kind = "event"
	event.Title = "Выход на работу"
	event.Date = &model.CardDate{From: "2026-11-16", To: "2026-11-16", Precision: "day"}
	event.EventStatus = "happened"
	event.Links = []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: q.ID, Sources: w.Sources}, {Kind: "context", TargetID: f.project("Work"), Sources: w.Sources}}
	var e model.CardReceipt
	f.call("card_write", event, &e)
	f.call("card_read", model.CardLookup{SpaceID: q.SpaceID, ID: e.Card.ID}, &read)
	if len(read.Detail.Links) != 2 || read.Detail.Date == nil || *read.Detail.Date != *event.Date || read.Detail.EventStatus != "happened" {
		t.Fatal(read)
	}
	bad := w
	bad.RequestID = "bad"
	bad.Title = "Нет цитаты"
	bad.Sources = []model.CardBasis{{TaskSourceChoice: model.TaskSourceChoice{Kind: "owner_turn", Quote: "этого тут нет"}}}
	var mismatch model.CardReceipt
	f.call("card_write", bad, &mismatch)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var replay model.CardReceipt
	f.call("card_write", w, &replay)
	if replay.Card != c.Card || replay.Outcome != "replayed" {
		t.Fatal(replay)
	}
	journal := filepath.Join(t.TempDir(), turnConversation+".jsonl")
	content := fmt.Sprintf(`{"conversation_id":"%[1]s","event_id":"e000001","role":"system","kind":"conversation_start","time":"2026-11-22T10:15:00Z","data":{"format":"aluna-journal/1"}}
{"conversation_id":"%[1]s","event_id":"e000002","turn_id":"t0007","role":"owner","kind":"message","time":"2026-11-22T10:15:01Z","text":"Денис вышел на работу в X"}
`, turnConversation)
	if err := os.WriteFile(journal, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	owner := model.Auth{Principal: "owner", Owner: true, Writable: true}
	if _, err := f.svc.SyncOnce(t.Context(), owner, "aluna", "mac", "personal", journal); err != nil {
		t.Fatal(err)
	}
	f.call("card_read", model.CardLookup{SpaceID: q.SpaceID, ID: mismatch.Card.ID}, &read)
	if read.Detail.Sources[0].State != "unconfirmed" {
		t.Fatal(read)
	}
	f.call("card_read", cardReadParams{CardLookup: q, Quotes: true}, &read)
	src := read.Detail.Sources[0]
	if src.State != "verified" || src.Quote != "вышел на работу" || src.Span == nil || src.Role != "owner" {
		t.Fatal(read)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.env.data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var copied int
	if err = db.QueryRow("SELECT count(*) FROM card_evidence WHERE json_type(source,'$.quote') IS NOT NULL").Scan(&copied); err != nil || copied != 0 {
		t.Fatal(copied, err)
	}
	var artifact string
	if err = db.QueryRow("SELECT artifact_id FROM event_revisions WHERE event_id=? AND revision=?", src.Ref.EventID, src.Ref.Revision).Scan(&artifact); err != nil {
		t.Fatal(err)
	}
	if _, err = f.svc.DeleteArtifact(t.Context(), owner, artifact); err != nil {
		t.Fatal(err)
	}
	f.call("card_read", q, &read)
	if !read.Detail.Sources[0].Unavailable || read.Detail.Sources[0].TaskTransitionSource != nil {
		t.Fatal(read)
	}
}

func TestCardPrivateDraftAndAtomicPublication(t *testing.T) {
	f := newTaskFixture(t)
	f.client = namedNoteClient(t, f.env, "aluna")
	w := model.CardWrite{SpaceID: "personal", SessionID: "test", RequestID: "draft", Action: "draft", Kind: "person", Title: "Ольга"}
	var draft, other, published model.CardReceipt
	f.call("card_write", w, &draft)
	q := model.CardLookup{SpaceID: w.SpaceID, ID: draft.Card.ID}
	f.client = namedNoteClient(t, f.env, "codex")
	f.call("card_read", q, nil)
	w.Action = "publish"
	w.Sources = []model.CardBasis{{TaskSourceChoice: *exactTaskSource(f.citation)}}
	w.RequestID = "same-name"
	f.call("card_write", w, &other)
	f.client = namedNoteClient(t, f.env, "aluna")
	w.ID = q.ID
	w.ExpectedRevision = 1
	w.RequestID = "publish"
	if msg := f.call("card_write", w, nil); !strings.Contains(msg, other.Card.ID) {
		t.Fatal(msg)
	}
	w.DistinctFrom = []string{other.Card.ID}
	w.Links = []model.CardLink[model.CardBasis]{{Kind: "context", TargetID: "missing", Sources: w.Sources}}
	f.call("card_write", w, nil)
	var read model.CardReadResult
	f.call("card_read", q, &read)
	if read.Detail.Publication != "draft" || read.Card.Revision != 1 {
		t.Fatal(read)
	}
	w.Links = nil
	f.call("card_write", w, &published)
	f.client = namedNoteClient(t, f.env, "codex")
	f.call("card_read", q, &read)
	if read.Card != published.Card || read.Detail.Publication != "published" {
		t.Fatal(read)
	}
	q.Revision = 1
	f.call("card_read", q, nil)
}

func TestCardReadLeavesQuotesOutUnlessAsked(t *testing.T) {
	f := newCardFixture(t)
	path := filepath.Join(t.TempDir(), turnConversation+".turn.json")
	writeTurnFixture(t, path, ownerTurnFixture)
	f.client = testNoteClient(t, mcpOwner{data: f.env.data, agent: "aluna", timeout: 5 * time.Second, turnFile: path}, "personal")
	message := model.CardBasis{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &model.SourceRef{EventID: f.span.EventID, Revision: f.span.Revision}}}
	checked := model.CardBasis{TaskSourceChoice: model.TaskSourceChoice{Kind: "assistant_turn"}, Reason: "я сама это проверила"}
	w := personRequest("new", "Тэд", f.says("Тэд"))
	w.SessionID = turnConversation
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("Живёт в Лиссабоне", f.says("Лиссабоне"), message, checked)}
	w.Links = []model.CardLink[model.CardBasis]{{Kind: "context", TargetID: f.project("Work"), Sources: []model.CardBasis{f.says("Созвон")}}}
	q := model.CardLookup{SpaceID: "personal", ID: f.write(w).Card.ID}

	type answer struct {
		model.CardReadResult
		Hint string
	}
	var full, short answer
	var raw json.RawMessage
	cardMCP(t, f.taskFixture, "card_read", cardReadParams{CardLookup: q, Quotes: true}, false, &full)
	cardMCP(t, f.taskFixture, "card_read", q, false, &raw)
	if err := json.Unmarshal(raw, &short); err != nil {
		t.Fatal(err)
	}
	t.Log(string(raw))
	if full.Hint != "" || short.Hint != fmt.Sprintf(cardReadHint, short.Card.ID, short.Card.Revision) || strings.Contains(string(raw), `"quote":`) || strings.Contains(string(raw), `"journal":`) {
		t.Fatal(full.Hint, string(raw))
	}
	sources := func(a answer) []model.CardEvidence {
		return slices.Concat(a.Detail.Sources, a.Detail.Lines[0].Sources, a.Detail.Links[0].Sources)
	}
	was, got := sources(full), sources(short)
	if len(was) != 5 || len(got) != 5 || short.Detail.Lines[0].N != 1 || short.Detail.Links[0].N != 1 {
		t.Fatal(was, got)
	}
	for i, words := range map[int]string{0: "Тэд", 1: "Лиссабоне", 4: "Созвон"} {
		if was[i].Quote != words || got[i].Ref != nil || *got[i].Span != *was[i].Span || got[i].State != model.TaskSourceVerified {
			t.Fatal(i, was[i], got[i])
		}
	}
	// Without a span the ref is the only address of the source.
	if got[2].N != 2 || got[2].Span != nil || got[2].Ref == nil || *got[2].Ref != *message.Ref {
		t.Fatal(got[2])
	}
	if was[3].Journal == nil || got[3].N != 3 || got[3].State != model.TaskSourcePending || got[3].Reason != checked.Reason {
		t.Fatal(was[3], got[3])
	}

	// The hint names the shown card and revision, so the quotes are not read from another one.
	alias := editRequest("alias", q.ID, 1)
	alias.SessionID, alias.AliasesAdd = turnConversation, []string{"Теодор"}
	if r := f.write(alias); r.Card.Revision != 2 {
		t.Fatal(r)
	}
	q.Revision = 1
	f.call("card_read", q, &short)
	if short.Card.Revision != 1 || !strings.Contains(short.Hint, "id="+short.Card.ID+", revision=1 and quotes=true") {
		t.Fatal(short.Card, short.Hint)
	}
}

func TestCardReadWithQuotesCanBePublishedBack(t *testing.T) {
	f := newCardFixture(t)
	message := model.CardBasis{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &model.SourceRef{EventID: f.span.EventID, Revision: f.span.Revision}}}
	w := personRequest("new", "Тэд", f.says("Тэд"))
	w.Aliases = []string{"Теодор"}
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("Живёт в Лиссабоне", f.says("Лиссабоне"), message)}
	w.Links = []model.CardLink[model.CardBasis]{{Kind: "context", TargetID: f.project("Work"), Sources: []model.CardBasis{f.says("Созвон")}}}
	id := f.write(w).Card.ID

	read := f.read(id)
	resend := func(sources []model.CardEvidence) (out []model.CardBasis) {
		for _, e := range sources {
			out = append(out, model.CardBasis{TaskSourceChoice: e.TaskSourceChoice, Reason: e.Reason})
		}
		return out
	}
	back := personRequest("back", read.Card.Title, message)
	back.ID, back.ExpectedRevision = id, read.Card.Revision
	back.Aliases, back.Sources = read.Detail.Aliases, resend(read.Detail.Sources)
	for _, l := range read.Detail.Lines {
		back.Lines = append(back.Lines, cardLine(l.Text, resend(l.Sources)...))
	}
	for _, l := range read.Detail.Links {
		back.Links = append(back.Links, model.CardLink[model.CardBasis]{Kind: l.Kind, TargetID: l.TargetID, Sources: resend(l.Sources)})
	}
	if r := f.write(back); r.Outcome != "updated" || r.Card.Revision != 2 {
		t.Fatal(r)
	}
	if got := f.read(id).Detail; !reflect.DeepEqual(got, read.Detail) {
		t.Fatal(read.Detail, got)
	}
}
