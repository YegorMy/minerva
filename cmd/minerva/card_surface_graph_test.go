package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
)

type graphFixture struct {
	*taskFixture
	clientRPC                *ownerclient.Client
	projectID, person, event string
	since                    time.Time
	root                     string
	sources                  []model.CardBasis
}

func newGraphFixture(t *testing.T) *graphFixture {
	f := newTaskFixture(t)
	f.client = namedNoteClient(t, f.env, "aluna")
	g := &graphFixture{taskFixture: f, root: t.TempDir(), since: time.Now().UTC().Add(-time.Hour)}
	g.projectID = f.project("Graphs")
	g.journal("source", []map[string]any{{"role": "owner", "kind": "message", "text": "Денис сообщил о новой работе в X"}})
	var page model.SearchPage
	f.call("source_search", map[string]string{"space_id": "personal", "text": "Денис"}, &page)
	if len(page.Results) != 1 {
		t.Fatal(page)
	}
	g.sources = []model.CardBasis{{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &page.Results[0].Ref}}}
	g.person = g.put("Денис", "person", nil, nil)
	g.event = g.put("Вышел на работу", "event", []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: g.person, Sources: g.sources}, {Kind: "context", TargetID: g.projectID, Sources: g.sources}}, nil)
	rpc, err := ownerclient.Open(t.Context(), f.env.data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rpc.Close)
	g.clientRPC = rpc
	return g
}
func (g *graphFixture) put(title, kind string, links []model.CardLink[model.CardBasis], distinct []string) string {
	w := model.CardWrite{SpaceID: "personal", Action: "publish", SessionID: "fixture", RequestID: "new-" + title, Kind: kind, Title: title, Sources: g.sources, Links: links, DistinctFrom: distinct}
	if kind == "event" {
		w.EventStatus = "happened"
		w.Date = &model.CardDate{From: "2026-11-09", To: "2026-11-12", Precision: "day"}
	}
	var out model.CardReceipt
	g.call("card_write", w, &out)
	return out.Card.ID
}
func (g *graphFixture) journal(name string, events []map[string]any) {
	g.t.Helper()
	// Preserve the adapter's journal key even for events imported in later passes.
	conv := "20261123-010000-" + name
	rows := append([]map[string]any{{"role": "system", "kind": "conversation_start", "data": map[string]any{"format": "aluna-journal/1"}}}, events...)
	var b strings.Builder
	for i, row := range rows {
		row["conversation_id"] = conv
		row["event_id"] = fmt.Sprintf("e%06d", i+1)
		if row["turn_id"] == nil {
			row["turn_id"] = "t0001"
		}
		row["time"] = g.since.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		raw, _ := json.Marshal(row)
		b.Write(raw)
		b.WriteByte('\n')
	}
	path := filepath.Join(g.root, conv+".jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		g.t.Fatal(err)
	}
	if _, err := g.svc.SyncOnce(g.t.Context(), model.Auth{Principal: "owner", Owner: true, Writable: true}, "aluna", "mac", "personal", path); err != nil {
		g.t.Fatal(err)
	}
}
func (g *graphFixture) surface(text string, edit func(*model.SurfaceCardsRequest)) []model.SurfaceCard {
	g.t.Helper()
	r := model.SurfaceCardsRequest{SpaceID: "personal", ConversationID: "test", Text: text}
	if edit != nil {
		edit(&r)
	}
	out, err := g.clientRPC.SurfaceCards(g.t.Context(), r)
	if err != nil {
		g.t.Fatal(err)
	}
	return out.Cards
}
func inAreas(ids ...string) func(*model.SurfaceCardsRequest) {
	return func(r *model.SurfaceCardsRequest) { r.ContextIDs = ids }
}
func TestSurfaceGraphAcrossConversations(t *testing.T) {
	g := newGraphFixture(t)
	cards := g.surface("написать ДЕНИСУ", inAreas(g.projectID))
	if len(cards) != 2 || cards[0].ID != g.person || cards[0].Why.Form != "ДЕНИСУ" || cards[0].Why.Kind != "alias" || cards[0].State != "" || cards[1].ID != g.event || cards[1].Why.Kind != "link" || cards[1].Why.Via != g.person || cards[1].Date.From == cards[1].Date.To {
		t.Fatal(cards)
	}
	if got := g.surface("Денис", nil); len(got) != 1 || got[0].ID != g.person {
		t.Fatal("no area, no event", got)
	}
	if got := g.surface("Денис", inAreas(g.project("Другой"))); len(got) != 1 {
		t.Fatal("other area", got)
	}
	if got := g.surface("Денис", func(r *model.SurfaceCardsRequest) { r.Context = "graphs" }); len(got) != 2 || got[1].ID != g.event {
		t.Fatal("legacy name", got)
	}
	if got := g.surface("денисов", inAreas(g.projectID)); len(got) != 0 {
		t.Fatal(got)
	}
	if got := g.surface("денис", func(r *model.SurfaceCardsRequest) {
		r.ContextIDs, r.Exclude = []string{g.projectID}, []string{g.person, g.event}
	}); len(got) != 0 {
		t.Fatal(got)
	}
	// An already shown person still brings an event that is not shown yet.
	if got := g.surface("Денис", func(r *model.SurfaceCardsRequest) {
		r.ContextIDs, r.Exclude = []string{g.projectID}, []string{g.person}
	}); len(got) != 1 || got[0].ID != g.event {
		t.Fatal(got)
	}
	// Neutral text surfaces nothing, whatever the area, seeds or earlier cards.
	if got := g.surface("", func(r *model.SurfaceCardsRequest) { r.Seeds, r.ContextIDs = []string{g.person}, []string{g.projectID} }); len(got) != 0 {
		t.Fatal(got)
	}
	if got := g.surface("Занимаешься?", func(r *model.SurfaceCardsRequest) { r.Context, r.Exclude = "graphs", []string{g.event} }); len(got) != 0 {
		t.Fatal(got)
	}
	// The event itself is reachable by name from anywhere.
	if got := g.surface("Вышел на работу", nil); len(got) != 1 || got[0].ID != g.event || got[0].Why.Kind != "alias" {
		t.Fatal(got)
	}
	if got := g.surface("Денис", func(r *model.SurfaceCardsRequest) { r.MaxBytes = 3; r.ContextIDs = []string{g.projectID} }); len(got) != 1 || got[0].ID != g.person || got[0].State != "" {
		t.Fatal(got)
	}
	// This neighbor of the event is two steps from the name.
	_ = g.put("Третий участник", "person", []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: g.event, Sources: g.sources}}, nil)
	if got := g.surface("Денис", inAreas(g.projectID)); len(got) != 2 {
		t.Fatal(got)
	}
}

// More than 32 stronger paths of the same person outside the allowed area must
// not push out a weaker admitted event, whichever card stores the participant.
func TestSurfaceGraphAdmissionBeforeNeighborCut(t *testing.T) {
	g := newGraphFixture(t)
	foreign := g.project("Чужая область")
	g.journal("boris", []map[string]any{{"role": "owner", "kind": "message", "text": "Борис вернулся из командировки"}})
	var page model.SearchPage
	g.call("source_search", map[string]string{"space_id": "personal", "text": "командировки"}, &page)
	if len(page.Results) != 1 {
		t.Fatal(page)
	}
	second := model.CardBasis{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &page.Results[0].Ref}}
	// Foreign events get two human bases for the participant link, so each path outweighs the local one.
	foreignSources := []model.CardBasis{g.sources[0], second}
	weak := g.put("Слабое событие", "event", []model.CardLink[model.CardBasis]{{Kind: "context", TargetID: g.projectID, Sources: g.sources}}, nil)
	boris := g.put("Борис", "person", []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: weak, Sources: g.sources}}, nil)
	for i := range 40 {
		g.put(fmt.Sprintf("Чужое %d", i), "event", []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: boris, Sources: foreignSources}, {Kind: "context", TargetID: foreign, Sources: g.sources}}, nil)
	}
	local := g.surface("Борис", inAreas(g.projectID))
	if len(local) != 2 || local[0].ID != boris || local[1].ID != weak || local[1].Why.Via != boris {
		t.Fatal(local)
	}
	// Ask for the foreign paths alone: each must weigh strictly more than the local one.
	all := g.surface("Борис", func(r *model.SurfaceCardsRequest) { r.ContextIDs, r.MaxItems = []string{foreign}, 40 })
	if len(all) < 2 {
		t.Fatal(all)
	}
	for _, c := range all[1:] {
		if c.Kind != "event" || c.Weight <= local[1].Weight {
			t.Fatal("foreign path not stronger than the local one", c, local[1])
		}
	}
	if got := g.surface("Борис", inAreas(foreign)); len(got) != 3 || got[1].Kind != "event" || got[1].ID == weak {
		t.Fatal(got)
	}
}

func TestSurfaceGraphReinforcement(t *testing.T) {
	g := newGraphFixture(t)
	query := func() model.SurfaceCard {
		cs := g.surface("Денису", inAreas(g.projectID))
		if len(cs) != 2 || cs[1].ID != g.event {
			t.Fatal(cs)
		}
		return cs[1]
	}
	base := query()
	shown := func(turn string) map[string]any {
		return map[string]any{"role": "memory", "kind": "surface", "turn_id": turn, "data": map[string]any{"status": "ok", "count": 1, "cards": []map[string]any{{"id": g.event, "revision": 1, "why": "link", "via": g.person, "path": base.Why.Path, "weight": base.Weight}}}}
	}
	read := func(turn string) map[string]any {
		return map[string]any{"role": "tool", "kind": "result", "turn_id": turn, "data": map[string]any{"status": "completed", "card": map[string]any{"operation": "card_read", "card_id": g.event, "revision": 2}}}
	}
	rows := []map[string]any{shown("t0001"), read("t0002")}
	g.journal("feed", rows)
	if v := query().Weight; v > base.Weight+1e-6 {
		t.Fatal("show or wrong-turn read amplified", v)
	}
	rows = append(rows, read("t0001"))
	g.journal("feed", rows)
	once := query().Weight
	if once <= base.Weight+.001 {
		t.Fatal(base.Weight, once)
	}
	for i := range 100 {
		turn := fmt.Sprintf("t%04d", i+3)
		rows = append(rows, shown(turn), read(turn))
	}
	g.journal("feed", rows)
	g.journal("feed", rows)
	if v := query().Weight; v > once+1e-6 || v < once-1e-6 {
		t.Fatal("same conversation counted twice", once, v)
	}
	g.journal("next", []map[string]any{shown("t0001"), read("t0001")})
	if v := query().Weight; v <= once+.001 {
		t.Fatal("new conversation not counted", once, v)
	}
	beforeMerge := query().Weight
	target := g.put("Первый день", "event", nil, nil)
	var rec model.CardReceipt
	g.call("card_write", model.CardWrite{SpaceID: "personal", SessionID: "fixture", RequestID: "merge-event", Action: "merge", ID: g.event, ExpectedRevision: 1, TargetID: target, TargetExpectedRevision: 1}, &rec)
	g.event = rec.Card.ID
	next := query()
	if delta := next.Weight - beforeMerge; delta > 1e-6 || delta < -1e-6 {
		t.Fatal("merge lost uses", beforeMerge, next.Weight)
	}
	base = next
	rows = append(rows, shown("t0900"), read("t0900"))
	g.journal("feed", rows)
	if delta := query().Weight - beforeMerge; delta > 1e-6 || delta < -1e-6 {
		t.Fatal("both canonical and former path counted", delta)
	}

}

// openedRows is one turn that surfaced the card and then opened id, a mark without a revision.
func openedRows(card model.SurfaceCard, id string) []map[string]any {
	return []map[string]any{
		{"role": "memory", "kind": "surface", "data": map[string]any{"status": "ok", "cards": []map[string]any{{"id": card.ID, "revision": card.Revision, "why": card.Why.Kind, "via": card.Why.Via, "path": card.Why.Path}}}},
		{"role": "tool", "kind": "result", "data": map[string]any{"status": "completed", "card": map[string]any{"operation": "card_read", "card_id": id}}},
	}
}

func TestSurfaceGraphCountsAnOpenWithoutRevision(t *testing.T) {
	g := newGraphFixture(t)
	base := g.surface("Денису", inAreas(g.projectID))[1]
	g.journal("opened", openedRows(base, base.ID))
	if got := g.surface("Денису", inAreas(g.projectID))[1]; got.Weight <= base.Weight+.001 {
		t.Fatal(base.Weight, got.Weight)
	}
}

func TestSurfaceGraphOpenByMergedIDCountsForTheTarget(t *testing.T) {
	g := newGraphFixture(t)
	former := g.event
	target := g.put("Первый день", "event", nil, nil)
	var rec model.CardReceipt
	g.call("card_write", model.CardWrite{SpaceID: "personal", SessionID: "fixture", RequestID: "merge-event", Action: "merge", ID: former, ExpectedRevision: 1, TargetID: target, TargetExpectedRevision: 1}, &rec)
	base := g.surface("Денису", inAreas(g.projectID))[1]
	g.journal("opened", openedRows(base, former))
	if got := g.surface("Денису", inAreas(g.projectID))[1]; base.ID != target || got.Weight <= base.Weight+.001 {
		t.Fatal(base, got)
	}
	held := g.surface("Денису", func(r *model.SurfaceCardsRequest) {
		r.ContextIDs, r.Exclude = []string{g.projectID}, []string{former}
	})
	if len(held) != 1 || held[0].ID != g.person {
		t.Fatal("the former id did not hide the target", held)
	}
}

func TestSurfaceGraphHumanMentionsAndHomonyms(t *testing.T) {
	g := newGraphFixture(t)
	g.put("Маша", "person", nil, nil)
	area := inAreas(g.projectID)
	weight := func() float64 {
		cards := g.surface("Денис", area)
		if len(cards) != 2 || cards[1].ID != g.event {
			t.Fatal("co-mention of a stranger or the event changed the set", cards)
		}
		return cards[1].Weight
	}
	base := weight()
	line := "Денис говорил с Машей, Вышел на работу и опять Вышел на работу"
	g.journal("agents", []map[string]any{{"role": "aluna", "kind": "message", "text": line}, {"role": "tool", "kind": "result", "text": line}})
	if w := weight(); math.Abs(w-base) > 1e-6 {
		t.Fatal("agent words contributed", base, w)
	}
	g.journal("people", []map[string]any{{"role": "owner", "kind": "message", "text": line}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := weight()
		if w > base+.01 {
			// One human message adds one mention, however often the name is repeated.
			if w > base+.05 {
				t.Fatalf("repeated name counted more than once: %v -> %v", base, w)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing human co-mention of an admitted pair", base, w)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Now the co-mention is the event's only participant basis. The same message
	// must not count twice: the weight returns to the base level.
	var lines model.SearchPage
	g.call("source_search", map[string]string{"space_id": "personal", "text": "Машей"}, &lines)
	var owner []model.Hit
	for _, h := range lines.Results {
		if h.Role == "user" {
			owner = append(owner, h)
		}
	}
	if len(owner) != 1 {
		t.Fatal(lines)
	}
	lineRef := owner[0].Ref
	var rec model.CardReceipt
	g.call("card_write", model.CardWrite{SpaceID: "personal", SessionID: "fixture", RequestID: "event-line-only", Action: "publish", Kind: "event", ID: g.event, ExpectedRevision: 1, Title: "Вышел на работу", EventStatus: "happened", Date: &model.CardDate{From: "2026-11-09", To: "2026-11-12", Precision: "day"}, Sources: g.sources, Links: []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: g.person, Sources: []model.CardBasis{{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &lineRef}}}}, {Kind: "context", TargetID: g.projectID, Sources: g.sources}}}, &rec)
	if rec.Card.ID != g.event {
		t.Fatal(rec)
	}
	if w := weight(); math.Abs(w-base) > .001 {
		t.Fatal("one human message counted twice", base, w)
	}
	w := model.CardWrite{SpaceID: "personal", SessionID: "fixture", RequestID: "other-denis", Action: "publish", Kind: "person", Title: "Директор", Aliases: []string{"Денис"}, Sources: g.sources, DistinctFrom: []string{g.person}}
	var c model.CardReceipt
	g.call("card_write", w, &c)
	if cards := g.surface("Денису", area); len(cards) != 2 || !cards[0].Why.Ambiguous || !cards[1].Why.Ambiguous || cards[0].Kind != "person" || cards[1].Kind != "person" {
		t.Fatal("ambiguous name led to an event", cards)
	}
	// Hiding one namesake does not resolve the name.
	if cards := g.surface("Денису", func(r *model.SurfaceCardsRequest) {
		r.ContextIDs, r.Exclude = []string{g.projectID}, []string{c.Card.ID}
	}); len(cards) != 1 || cards[0].ID != g.person || !cards[0].Why.Ambiguous {
		t.Fatal("excluded namesake resolved the name", cards)
	}
	exact := g.put("Денису", "person", nil, []string{c.Card.ID, g.person})
	if cards := g.surface("ДЕНИСУ", area); len(cards) != 1 || cards[0].ID != exact || cards[0].Why.Ambiguous {
		t.Fatal("exact spelling did not win", cards)
	}
}
func TestSurfaceGraphWithdrawnEvidence(t *testing.T) {
	g := newGraphFixture(t)
	g.journal("area", []map[string]any{{"role": "owner", "kind": "message", "text": "Проект запущен в Graphs"}})
	var page model.SearchPage
	g.call("source_search", map[string]string{"space_id": "personal", "text": "запущен"}, &page)
	if len(page.Results) != 1 {
		t.Fatal(page)
	}
	areaSource := []model.CardBasis{{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &page.Results[0].Ref}}}
	launch := g.put("Запуск", "event", []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: g.person, Sources: g.sources}, {Kind: "context", TargetID: g.projectID, Sources: areaSource}}, nil)
	if cards := g.surface("Денис", inAreas(g.projectID)); len(cards) != 3 {
		t.Fatal(cards)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(g.env.data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var aid string
	if err := db.QueryRow("SELECT artifact_id FROM event_revisions WHERE event_id=? AND revision=1", page.Results[0].Ref.EventID).Scan(&aid); err != nil {
		t.Fatal(err)
	}
	if _, err := g.svc.DeleteArtifact(t.Context(), model.Auth{Owner: true, Writable: true, Principal: "owner"}, aid); err != nil {
		t.Fatal(err)
	}
	// Only the area basis is gone: the event stays readable but no longer follows the person.
	if cards := g.surface("Денис", inAreas(g.projectID)); len(cards) != 2 || cards[1].ID != g.event {
		t.Fatal("withdrawn context basis still admitted the event", cards)
	}
	if cards := g.surface("Запуск", nil); len(cards) != 1 || cards[0].ID != launch || cards[0].Why.Kind != "alias" {
		t.Fatal("event lost by its own name", cards)
	}
	var first string
	if err := db.QueryRow("SELECT artifact_id FROM event_revisions WHERE event_id=? AND revision=1", g.sources[0].Ref.EventID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if _, err := g.svc.DeleteArtifact(t.Context(), model.Auth{Owner: true, Writable: true, Principal: "owner"}, first); err != nil {
		t.Fatal(err)
	}
	if cards := g.surface("Денис", inAreas(g.projectID)); len(cards) != 0 {
		t.Fatal("cached deleted evidence surfaced", cards)
	}
}
