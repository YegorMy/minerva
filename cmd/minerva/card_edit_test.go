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
)

const cardEditConv = `[{"conversation_id":"conv-card","title":"c","current_node":"n1","mapping":{
"root":{"id":"root","message":null,"parent":null,"children":["n1"]},
"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":20,"content":{"content_type":"text","parts":["Тэд живёт в Лиссабоне. Созвон в четверг. Созвон отменён."]}},"parent":"root","children":[]}}}]`

type cardFixture struct {
	*taskFixture
	span model.SpanRef
	text string
}

func newCardFixture(t *testing.T) *cardFixture {
	t.Helper()
	e := newEvEnv(t)
	export := filepath.Join(e.dir, "cards")
	if err := os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(export, "conversations.json"), []byte(cardEditConv), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.run("import", "--provider", "chatgpt", "--path", export, "--origin", "cards", "--space", "personal", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	f := &cardFixture{taskFixture: startTaskFixture(t, e)}
	f.client = namedNoteClient(t, e, "aluna")
	var found model.SearchPage
	f.call("source_search", map[string]string{"space_id": "personal", "text": "Лиссабоне"}, &found)
	var page model.SourcePage
	f.call("source_around", model.SourceAroundRequest{Ref: found.Results[0].Ref}, &page)
	f.span, f.text = page.Items[0].Parts[0].Ref, page.Items[0].Parts[0].Text
	return f
}

// says cites words of the imported message by their exact span.
func (f *cardFixture) says(words string) model.CardBasis {
	f.t.Helper()
	start := strings.Index(f.text, words)
	if start < 0 {
		f.t.Fatal(words)
	}
	span := f.span
	span.Start, span.End = start, start+len(words)
	return model.CardBasis{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &model.SourceRef{EventID: span.EventID, Revision: span.Revision}, Span: &span, Quote: words}}
}

// stored reads a revision as the database keeps it: source ids instead of quotes.
func (f *cardFixture) stored(id string, revision int64) (body model.CardBody[string]) {
	f.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.env.data, "minerva.db")+"?mode=ro")
	if err != nil {
		f.t.Fatal(err)
	}
	defer db.Close()
	var raw []byte
	if err := db.QueryRow("SELECT body FROM card_revisions WHERE card_id=? AND revision=?", id, revision).Scan(&raw); err != nil {
		f.t.Fatal(err)
	}
	if strings.Contains(string(raw), `"n":`) {
		f.t.Fatal("row numbers were stored", string(raw))
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		f.t.Fatal(err)
	}
	return body
}

func (f *cardFixture) write(w model.CardWrite) model.CardReceipt {
	f.t.Helper()
	var receipt model.CardReceipt
	f.call("card_write", w, &receipt)
	return receipt
}

func (f *cardFixture) refused(w model.CardWrite, want string) string {
	f.t.Helper()
	msg := f.call("card_write", w, nil)
	if !strings.Contains(msg, want) {
		f.t.Fatalf("want %q, got %q", want, msg)
	}
	return msg
}

func (f *cardFixture) read(id string) (card model.CardReadResult) {
	f.t.Helper()
	f.call("card_read", cardReadParams{CardLookup: model.CardLookup{SpaceID: "personal", ID: id}, Quotes: true}, &card)
	return card
}

func cardRequest(request, action string) model.CardWrite {
	return model.CardWrite{SpaceID: "personal", SessionID: "edit", RequestID: request, Action: action}
}

func editRequest(request, id string, revision int64, changes ...model.CardChange) model.CardWrite {
	w := cardRequest(request, "edit")
	w.ID, w.ExpectedRevision, w.Changes = id, revision, changes
	return w
}

func personRequest(request, title string, source model.CardBasis) model.CardWrite {
	w := cardRequest(request, "publish")
	w.Kind, w.Title, w.Sources = "person", title, []model.CardBasis{source}
	return w
}

func cardLine(text string, sources ...model.CardBasis) model.CardLine[model.CardBasis] {
	return model.CardLine[model.CardBasis]{Text: text, Sources: sources}
}

func TestCardEditAddsALineAndCarriesTheStoredRows(t *testing.T) {
	f := newCardFixture(t)
	path := filepath.Join(t.TempDir(), turnConversation+".turn.json")
	writeTurnFixture(t, path, ownerTurnFixture)
	f.client = testNoteClient(t, mcpOwner{data: f.env.data, agent: "aluna", timeout: 5 * time.Second, turnFile: path}, "personal")
	said := model.CardBasis{TaskSourceChoice: model.TaskSourceChoice{Kind: "assistant_turn"}, Reason: "я сама это проверила"}
	w := personRequest("new", "Тэд", f.says("Тэд"))
	w.SessionID = turnConversation
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("Живёт в Лиссабоне", f.says("в Лиссабоне")), cardLine("Ждёт ответа", said)}
	id := f.write(w).Card.ID

	edit := editRequest("add", id, 1, model.CardChange{Op: "add", List: "lines", Before: new(1), Text: "Созвон в четверг", Sources: []model.CardBasis{f.says("Созвон в четверг")}})
	edit.SessionID = turnConversation
	if r := f.write(edit); r.Outcome != "updated" || r.Card.Revision != 2 || r.Card.Title != "Тэд" || r.Card.Kind != "person" {
		t.Fatal(r)
	}
	before, after := f.stored(id, 1), f.stored(id, 2)
	if after.Publication != "published" || !reflect.DeepEqual(after.Sources, before.Sources) || len(after.Lines) != 3 || !reflect.DeepEqual(after.Lines[1:], before.Lines) {
		t.Fatal(before, after)
	}
	lines := f.read(id).Detail.Lines
	if lines[0].N != 1 || lines[1].N != 2 || lines[2].N != 3 || lines[0].Sources[0].N != 1 || lines[1].Sources[0].Quote != "в Лиссабоне" || lines[2].Sources[0].Reason != said.Reason {
		t.Fatal(lines)
	}
}

func TestCardEditNewClaimStandsOnlyOnNamedSources(t *testing.T) {
	f := newCardFixture(t)
	planned, cancelled := f.says("Созвон в четверг"), f.says("Созвон отменён")
	w := cardRequest("new", "publish")
	w.Kind, w.Title, w.EventStatus, w.Sources = "event", "Созвон", "planned", []model.CardBasis{planned}
	w.Date = &model.CardDate{From: "2026-12-24", To: "2026-12-24", Precision: "day"}
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("Созвон в четверг", planned, f.says("четверг"))}
	id := f.write(w).Card.ID

	f.refused(editRequest("line", id, 1, model.CardChange{Op: "change", List: "lines", N: 1, Text: "Созвон отменён"}), "changes[0].sources: the line would have no source")
	for name, change := range map[string]func(*model.CardWrite){
		"status": func(w *model.CardWrite) { w.EventStatus = "cancelled" },
		"date": func(w *model.CardWrite) {
			w.Date = &model.CardDate{From: "2026-12-25", To: "2026-12-25", Precision: "day"}
		},
		"title": func(w *model.CardWrite) { w.Title = "Созвон отменён" },
	} {
		bare := editRequest(name, id, 1)
		change(&bare)
		f.refused(bare, "sources: a published card would have no source")
	}

	cancel := editRequest("cancel", id, 1, model.CardChange{Op: "change", List: "lines", N: 1, Text: "Созвон отменён", KeepSources: []int{2}, Sources: []model.CardBasis{cancelled}})
	cancel.EventStatus, cancel.Sources = "cancelled", []model.CardBasis{cancelled}
	f.write(cancel)
	before, after := f.stored(id, 1), f.stored(id, 2)
	added := after.Sources[0]
	if after.EventStatus != "cancelled" || len(after.Sources) != 1 || added == before.Sources[0] || !slices.Equal(after.Lines[0].Sources, []string{before.Lines[0].Sources[1], added}) {
		t.Fatal(before, after)
	}

	alias := editRequest("alias", id, 2)
	alias.AliasesAdd = []string{"Звонок Тэду"}
	f.write(alias)
	if got := f.stored(id, 3); !slices.Equal(got.Aliases, alias.AliasesAdd) || !reflect.DeepEqual(got.Sources, after.Sources) {
		t.Fatal(got)
	}

	// An empty keep_sources differs from an absent one: only the new source stays.
	only := editRequest("only", id, 3, model.CardChange{Op: "change", List: "lines", N: 1, KeepSources: []int{}, Sources: []model.CardBasis{f.says("отменён")}})
	f.write(only)
	if got := f.stored(id, 4).Lines[0].Sources; len(got) != 1 || slices.Contains(after.Lines[0].Sources, got[0]) {
		t.Fatal(got)
	}
}

func TestCardEditAfterMergeKeepsHiddenRowsAndTheShownSource(t *testing.T) {
	f := newCardFixture(t)
	name := f.says("Тэд")
	colleague := f.write(personRequest("maria", "Мария", name)).Card.ID
	project := f.project("Work")
	w := personRequest("ted", "Тэд", name)
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("Живёт в Лиссабоне", f.says("Лиссабоне")), cardLine("Ждёт созвона", f.says("Созвон"))}
	w.Links = []model.CardLink[model.CardBasis]{{Kind: "colleague", TargetID: colleague, Sources: []model.CardBasis{name}}, {Kind: "context", TargetID: project, Sources: []model.CardBasis{name}}}
	id := f.write(w).Card.ID
	// The other author cites the same words, so the merged line holds them twice.
	f.client = namedNoteClient(t, f.env, "codex")
	other := personRequest("fedor", "Фёдор", name)
	other.Lines = []model.CardLine[model.CardBasis]{cardLine("Живёт в Лиссабоне", f.says("Лиссабоне"), f.says("четверг"))}
	duplicate := f.write(other).Card.ID
	merge := cardRequest("merge", "merge")
	merge.ID, merge.ExpectedRevision, merge.TargetID, merge.TargetExpectedRevision = duplicate, 1, id, 1
	if _, err := f.svc.WriteCard(t.Context(), model.Auth{Principal: "owner", Owner: true, Writable: true}, model.CardMutation{CardWrite: merge}); err != nil {
		t.Fatal(err)
	}
	f.client = namedNoteClient(t, f.env, "aluna")
	retire := cardRequest("retire", "retire")
	retire.ID, retire.ExpectedRevision = colleague, 1
	f.write(retire)

	merged, shown := f.stored(id, 2), f.read(id).Detail
	if len(merged.Lines[0].Sources) != 3 || len(shown.Lines[0].Sources) != 2 || shown.Lines[0].Sources[0].N != 1 || shown.Lines[0].Sources[1].N != 3 ||
		len(merged.Links) != 2 || len(shown.Links) != 1 || shown.Links[0].N != 2 {
		t.Fatal(merged, shown)
	}

	f.write(editRequest("second", id, 2, model.CardChange{Op: "change", List: "lines", N: 2, Text: "Ждёт созвона в четверг", KeepSources: []int{1}}))
	if got := f.stored(id, 3); !reflect.DeepEqual(got.Lines[0], merged.Lines[0]) || !reflect.DeepEqual(got.Links, merged.Links) || !reflect.DeepEqual(got.Sources, merged.Sources) {
		t.Fatal(got)
	}
	f.write(editRequest("first", id, 3, model.CardChange{Op: "change", List: "lines", N: 1, Text: "Созвон в четверг", KeepSources: []int{shown.Lines[0].Sources[1].N}}))
	if got := f.stored(id, 4).Lines[0].Sources; !slices.Equal(got, merged.Lines[0].Sources[2:]) || f.read(id).Detail.Lines[0].Sources[0].Quote != "четверг" {
		t.Fatal(got)
	}
}

func TestCardEditCountsRowsInTheStoredRevision(t *testing.T) {
	f := newCardFixture(t)
	source := []model.CardBasis{f.says("Тэд")}
	home, work := f.project("Home"), f.project("Work")
	w := personRequest("new", "Тэд", source[0])
	w.Action = "draft"
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("a", source...), cardLine("b", source...), cardLine("c", source...), cardLine("d", source...)}
	w.Links = []model.CardLink[model.CardBasis]{{Kind: "context", TargetID: home, Sources: source}}
	id := f.write(w).Card.ID

	add := func(text string, before *int) model.CardChange {
		return model.CardChange{Op: "add", List: "lines", Before: before, Text: text, Sources: source}
	}
	f.write(editRequest("shuffle", id, 1,
		model.CardChange{Op: "remove", List: "lines", N: 1},
		model.CardChange{Op: "change", List: "lines", N: 4, Before: new(1)},
		add("x", new(3)), add("y", new(3)), add("z", nil), add("w", new(5)),
		model.CardChange{Op: "remove", List: "links", N: 1},
		model.CardChange{Op: "add", List: "links", Kind: "context", TargetID: work, Sources: source},
	))
	got := f.stored(id, 2)
	var texts []string
	for _, l := range got.Lines {
		texts = append(texts, l.Text)
	}
	if got.Publication != "draft" || strings.Join(texts, "") != "dbxyczw" || len(got.Links) != 1 || got.Links[0].TargetID != work {
		t.Fatal(got)
	}

	remove := func(n int) model.CardChange { return model.CardChange{Op: "remove", List: "lines", N: n} }
	for i, bad := range []struct {
		changes []model.CardChange
		want    string
	}{
		{[]model.CardChange{remove(1), remove(1)}, "changes[1].n: another change already names this row"},
		{[]model.CardChange{remove(8)}, "changes[0].n: the stored revision has no row with this number"},
		{[]model.CardChange{add("q", new(0))}, "changes[0].before: "},
		{[]model.CardChange{add("q", new(9))}, "changes[0].before: "},
		{[]model.CardChange{{Op: "change", List: "lines", N: 1, KeepSources: []int{2}}}, "changes[0].keep_sources[0]: the stored revision has no source with this number"},
		{[]model.CardChange{{Op: "change", List: "links", N: 1, KeepSources: []int{}}}, "changes[0].sources: the link would have no source"},
		{[]model.CardChange{{Op: "change", List: "lines", N: 1, Before: new(2)}}, "changes nothing"},
		{nil, "changes nothing"},
	} {
		f.refused(editRequest(fmt.Sprint("bad", i), id, 2, bad.changes...), bad.want)
	}
	alias := editRequest("alias", id, 2)
	alias.AliasesRemove = []string{"Нет такого"}
	f.refused(alias, "aliases_remove[0]: the card has no such alias")
	whole := editRequest("whole", id, 2)
	whole.Lines = w.Lines
	f.refused(whole, "omit kind, lines")
	// Taken as a full snapshot, this request would drop every line.
	mixed := personRequest("mixed", "Тэд", source[0])
	mixed.Action, mixed.ID, mixed.ExpectedRevision, mixed.Changes = "draft", id, 2, []model.CardChange{remove(1)}
	f.refused(mixed, "apply only to action=edit")
}

func TestCardWriteRefusalNamesTheSourceAndReason(t *testing.T) {
	f := newCardFixture(t)
	good := f.says("Созвон в четверг")
	short, wrong, bare, missing := good, good, good, good
	short.Quote = "Созвон в четверг"[:len(good.Quote)-2]
	wrong.Quote = "Созвон в пятницу"
	bare.Quote = ""
	missing.Span, missing.Quote, missing.Ref = nil, "", &model.SourceRef{EventID: "evt_missing", Revision: 1}
	length := fmt.Sprintf("the quote is %d bytes, its span covers %d", len(short.Quote), len(good.Quote))

	w := personRequest("lines", "Тэд", good)
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("Первая", good), cardLine("Вторая", good, short)}
	messages := []string{f.refused(w, "lines[1].sources[1]: "+length)}
	w.Lines = []model.CardLine[model.CardBasis]{cardLine("Первая", wrong)}
	messages = append(messages, f.refused(w, "lines[0].sources[0]: the quote differs from the source"))
	w.Lines = nil
	w.Links = []model.CardLink[model.CardBasis]{{Kind: "context", TargetID: f.project("Work"), Sources: []model.CardBasis{wrong}}}
	messages = append(messages, f.refused(w, "links[0].sources[0]: the quote differs from the source"))
	w.Action, w.Links, w.Sources = "draft", nil, []model.CardBasis{good, missing}
	messages = append(messages, f.refused(w, "sources[1]: the source message is not available"))

	id := f.write(personRequest("new", "Тэд", good)).Card.ID
	add := func(source model.CardBasis) model.CardChange {
		return model.CardChange{Op: "add", List: "lines", Text: "Новая", Sources: []model.CardBasis{good, source}}
	}
	messages = append(messages,
		f.refused(editRequest("short", id, 1, add(short)), "changes[0].sources[1]: "+length),
		f.refused(editRequest("wrong", id, 1, add(wrong)), "changes[0].sources[1]: the quote differs from the source"),
		f.refused(editRequest("bare", id, 1, add(bare)), "changes[0].sources[1]: a span needs its exact quote"))
	top := editRequest("top", id, 1)
	top.Sources = []model.CardBasis{bare}
	messages = append(messages, f.refused(top, "sources[0]: a span needs its exact quote; update a card with action=edit, which keeps its sources without quotes, or read the quotes with card_read quotes=true"))
	for _, msg := range messages {
		if strings.Contains(msg, "Созвон") || strings.Contains(msg, "Перва") || strings.Contains(msg, "evt_") {
			t.Fatal("request text in the refusal:", msg)
		}
	}
}

func TestCardEditReplaysByRequestID(t *testing.T) {
	f := newCardFixture(t)
	publish := personRequest("new", "Тэд", f.says("Тэд"))
	made := f.write(publish)
	edit := editRequest("edit", made.Card.ID, 1)
	edit.AliasesAdd = []string{"Теодор"}
	edited := f.write(edit)
	if r := f.write(edit); r.Outcome != "replayed" || r.Card != edited.Card {
		t.Fatal(r)
	}
	if r := f.write(publish); r.Outcome != "replayed" || r.Card != made.Card {
		t.Fatal(r)
	}
	edit.AliasesAdd = []string{"Тео"}
	f.refused(edit, "request_reused")
}
