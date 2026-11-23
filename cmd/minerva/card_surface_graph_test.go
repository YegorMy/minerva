package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/ownerclient"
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
func TestSurfaceGraphAcrossConversations(t *testing.T) {
	g := newGraphFixture(t)
	cards := g.surface("написать ДЕНИСУ", nil)
	if len(cards) != 2 || cards[0].ID != g.person || cards[0].Why.Form != "ДЕНИСУ" || cards[0].Why.Kind != "alias" || !strings.Contains(cards[0].State, "Graphs") || cards[1].ID != g.event || cards[1].Why.Via != g.person || cards[1].Date.From == cards[1].Date.To {
		t.Fatal(cards)
	}
	if got := g.surface("денисов", nil); len(got) != 0 {
		t.Fatal(got)
	}
	if got := g.surface("денис", func(r *model.SurfaceCardsRequest) { r.Exclude = []string{g.person, g.event} }); len(got) != 0 {
		t.Fatal(got)
	}
	if got := g.surface("", func(r *model.SurfaceCardsRequest) { r.Seeds = []string{g.person} }); len(got) != 1 || got[0].ID != g.event {
		t.Fatal(got)
	}
	if got := g.surface("", func(r *model.SurfaceCardsRequest) { r.Context = "graphs" }); len(got) != 2 || got[0].Why.Kind != "context" {
		t.Fatal(got)
	}
	if got := g.surface("Денис", func(r *model.SurfaceCardsRequest) { r.MaxBytes = 3 }); len(got) != 1 || got[0].ID != g.person || got[0].State != "" {
		t.Fatal(got)
	}
	// This neighbor of the event is two steps from the name.
	_ = g.put("Третий участник", "person", []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: g.event, Sources: g.sources}}, nil)
	if got := g.surface("Денис", nil); len(got) != 2 {
		t.Fatal(got)
	}
}
func TestSurfaceGraphReinforcement(t *testing.T) {
	g := newGraphFixture(t)
	query := func() model.SurfaceCard {
		cs := g.surface("Денису", nil)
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

func TestSurfaceGraphHumanMentionsAndHomonyms(t *testing.T) {
	g := newGraphFixture(t)
	other := g.put("Маша", "person", nil, nil)
	line := "Денис говорил с Машей и опять с Машей"
	g.journal("agents", []map[string]any{{"role": "aluna", "kind": "message", "text": line}, {"role": "tool", "kind": "result", "text": line}})
	if got := g.surface("Денис", nil); len(got) != 2 {
		t.Fatal("agent words contributed", got)
	}
	g.journal("people", []map[string]any{{"role": "owner", "kind": "message", "text": line}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		cards := g.surface("Денис", nil)
		if len(cards) == 3 && cards[2].ID == other {
			if w := cards[2].Weight; w < .399 || w > .401 {
				t.Fatalf("repeated name should count once, weight=%v", w)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing human co-mention", cards)
		}
		time.Sleep(10 * time.Millisecond)
	}
	w := model.CardWrite{SpaceID: "personal", SessionID: "fixture", RequestID: "other-denis", Action: "publish", Kind: "person", Title: "Директор", Aliases: []string{"Денис"}, Sources: g.sources, DistinctFrom: []string{g.person}}
	var c model.CardReceipt
	g.call("card_write", w, &c)
	if cards := g.surface("Денису", nil); len(cards) != 2 || !cards[0].Why.Ambiguous || !cards[1].Why.Ambiguous {
		t.Fatal("ambiguous name seeded neighbors", cards)
	}
	exact := g.put("Денису", "person", nil, []string{c.Card.ID, g.person})
	if cards := g.surface("ДЕНИСУ", nil); len(cards) != 1 || cards[0].ID != exact || cards[0].Why.Ambiguous {
		t.Fatal("exact spelling did not win", cards)
	}
}
func TestSurfaceGraphWithdrawnEvidence(t *testing.T) {
	g := newGraphFixture(t)
	if cards := g.surface("Денис", nil); len(cards) != 2 {
		t.Fatal(cards)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(g.env.data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var aid string
	if err := db.QueryRow("SELECT artifact_id FROM event_revisions WHERE event_id=? AND revision=1", g.sources[0].Ref.EventID).Scan(&aid); err != nil {
		t.Fatal(err)
	}
	if _, err := g.svc.DeleteArtifact(t.Context(), model.Auth{Owner: true, Writable: true, Principal: "owner"}, aid); err != nil {
		t.Fatal(err)
	}
	if cards := g.surface("Денис", nil); len(cards) != 0 {
		t.Fatal("cached deleted evidence surfaced", cards)
	}
}
