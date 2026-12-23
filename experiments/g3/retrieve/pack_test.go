package retrieve_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/model"
)

func span(n int) model.SpanRef {
	return model.SpanRef{EventID: fmt.Sprintf("evt_%03d", n), Revision: 1, PartIndex: 0, Start: 0, End: 10}
}

func memRef(n int) model.MemoryRef {
	return model.MemoryRef{Kind: model.RefBelief, ID: fmt.Sprintf("bel_%03d", n), Revision: 1}
}

func raw(n int, text string) retrieve.RawItem {
	return retrieve.RawItem{Span: span(n), Text: text, Role: "user"}
}

type payload struct {
	Items []retrieve.WireItem `json:"items"`
}

func decode(t *testing.T, pc retrieve.PackedContext) payload {
	t.Helper()
	var p payload
	if !utf8.Valid(pc.Payload) {
		t.Fatal("payload is not UTF-8")
	}
	if err := json.Unmarshal(pc.Payload, &p); err != nil {
		t.Fatalf("payload is not the container: %v", err)
	}
	return p
}

func TestG04RoundRobinAcrossThreeQueues(t *testing.T) {
	c := retrieve.Candidates{
		Raw:      []retrieve.RawItem{raw(1, "r1"), raw(2, "r2"), raw(3, "r3")},
		Memory:   []retrieve.MemoryItem{{Ref: memRef(1), Text: "m1", Status: "active"}, {Ref: memRef(2), Text: "m2", Status: "active"}},
		Evidence: []retrieve.EvidenceItem{{Span: span(11), Text: "e1", Role: "user", ViaMemory: memRef(1)}, {Span: span(12), Text: "e2", Role: "user", ViaMemory: memRef(1)}},
	}
	pc, err := retrieve.Pack(retrieve.DefaultH1(), c)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, w := range decode(t, pc).Items {
		texts = append(texts, w.Text)
	}
	if got := strings.Join(texts, ","); got != "r1,m1,e1,r2,m2,e2,r3" {
		t.Fatalf("order %s", got)
	}
	if pc.Delivered != 7 || len(pc.Included) != 7 || pc.Reason != retrieve.ReasonNone || pc.PayloadSHA != ident.HashBytes(pc.Payload) {
		t.Fatalf("packed %+v", pc)
	}
	again, _ := retrieve.Pack(retrieve.DefaultH1(), c)
	if string(again.Payload) != string(pc.Payload) || again.PayloadSHA != pc.PayloadSHA {
		t.Fatal("pack is not deterministic")
	}
	t1, ok := pc.Map.Resolve(pc.Included[0])
	if !ok || t1.Span == nil || *t1.Span != span(1) || t1.Mem != nil || t1.Validate() != nil {
		t.Fatalf("map %+v", t1)
	}
	t2, _ := pc.Map.Resolve(pc.Included[1])
	if t2.Mem == nil || *t2.Mem != memRef(1) || t2.Span != nil || t2.TextSHA != ident.HashBytes([]byte("m1")) {
		t.Fatalf("map %+v", t2)
	}
	if _, ok := pc.Map.Resolve("c999"); ok {
		t.Fatal("foreign id resolved")
	}
	if (retrieve.CitationTarget{}).Validate() == nil || (retrieve.CitationTarget{Span: &model.SpanRef{}, Mem: &model.MemoryRef{}}).Validate() == nil {
		t.Fatal("target must hold exactly one ref")
	}
}

func TestG04DedupKeepsFirstExactRefOnly(t *testing.T) {
	over := span(1)
	over.End = 5 // overlapping but different range: not a duplicate
	c := retrieve.Candidates{
		Raw:      []retrieve.RawItem{raw(1, "same")},
		Evidence: []retrieve.EvidenceItem{{Span: span(1), Text: "same", Role: "user", ViaMemory: memRef(1)}, {Span: over, Text: "same"[:2], Role: "user", ViaMemory: memRef(1)}},
		Memory:   []retrieve.MemoryItem{{Ref: memRef(1), Text: "m", Status: "active"}, {Ref: memRef(1), Text: "m", Status: "active"}},
	}
	pc, err := retrieve.Pack(retrieve.DefaultH1(), c)
	if err != nil {
		t.Fatal(err)
	}
	if pc.Delivered != 3 || len(pc.Diag.Ranked) != 3 {
		t.Fatalf("dedup: delivered %d ranked %d", pc.Delivered, len(pc.Diag.Ranked))
	}
}

func TestG04CapIsExactWholeItemSkipAndNoTruncation(t *testing.T) {
	p := retrieve.DefaultH1()
	huge := strings.Repeat("я", 9000) // 18000 bytes: can never fit
	var rawItems []retrieve.RawItem
	rawItems = append(rawItems, raw(1, huge)) // oversized first item
	for i := 2; i <= 40; i++ {
		rawItems = append(rawItems, raw(i, fmt.Sprintf("item %d <&> \"q\" \n %s 🙂", i, strings.Repeat("щ", 350-i*8))))
	}
	pc, err := retrieve.Pack(p, retrieve.Candidates{Raw: rawItems})
	if err != nil {
		t.Fatal(err)
	}
	if len(pc.Payload) > p.ContextCapBytes || len(pc.Payload) < p.ContextCapBytes-700 {
		t.Fatalf("payload %d bytes, cap %d", len(pc.Payload), p.ContextCapBytes)
	}
	items := decode(t, pc).Items
	if len(items) != pc.Delivered || len(pc.Diag.Oversized) != 1 || len(pc.Diag.BudgetDropped) == 0 {
		t.Fatalf("delivered %d oversized %v dropped %d", pc.Delivered, pc.Diag.Oversized, len(pc.Diag.BudgetDropped))
	}
	byText := map[string]bool{}
	for _, r := range rawItems {
		byText[r.Text] = true
	}
	for _, w := range items {
		if !byText[w.Text] {
			t.Fatalf("text was altered or truncated: %q", w.Text)
		}
	}
	if !strings.Contains(string(pc.Payload), `<&>`) {
		t.Fatal("payload must be compact JSON without HTML escaping")
	}
	// skipping continues: some item ranked after the first budget-dropped one is included
	incl := map[retrieve.ContextID]bool{}
	for _, id := range pc.Included {
		incl[id] = true
	}
	later := false
	for _, id := range pc.Diag.Ranked {
		later = later || id > pc.Diag.BudgetDropped[0] && incl[id]
	}
	if !later {
		t.Fatal("packing stopped at the first dropped item")
	}
	// maximality: each budget-dropped whole item would still not fit
	bySHA := map[ident.SHA256]string{}
	for _, r := range rawItems {
		bySHA[ident.HashBytes([]byte(r.Text))] = r.Text
	}
	for _, id := range pc.Diag.BudgetDropped {
		tg, ok := pc.Map.Resolve(id)
		if !ok {
			t.Fatalf("dropped %s unmapped", id)
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(retrieve.WireItem{ID: string(id), Kind: "source", Text: bySHA[tg.TextSHA], Role: "user"})
		if len(pc.Payload)+buf.Len() <= p.ContextCapBytes {
			t.Fatalf("dropped item %s would have fit", id)
		}
	}
	// the payload hash covers exactly the sent bytes
	if pc.PayloadSHA != ident.HashBytes(pc.Payload) {
		t.Fatal("payload sha")
	}
}

func TestG04ExactFillAtTheCap(t *testing.T) {
	p := retrieve.DefaultH1()
	base, err := retrieve.Pack(p, retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, "x")}})
	if err != nil {
		t.Fatal(err)
	}
	// one item with text length chosen so the payload is exactly the cap, then one byte more
	n := p.ContextCapBytes - len(base.Payload) + 1
	fit, err := retrieve.Pack(p, retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, strings.Repeat("a", n))}})
	if err != nil || len(fit.Payload) != p.ContextCapBytes || fit.Delivered != 1 {
		t.Fatalf("exact fill: %d bytes delivered %d err %v", len(fit.Payload), fit.Delivered, err)
	}
	over, err := retrieve.Pack(p, retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, strings.Repeat("a", n+1))}})
	if err != nil || over.Delivered != 0 || len(over.Diag.Oversized) != 1 || over.Reason != retrieve.ReasonAllBudgetDropped {
		t.Fatalf("one byte over: delivered %d reason %s err %v", over.Delivered, over.Reason, err)
	}
}

func TestG04WireIsAnAllowlistWithRenderedTimesAndScope(t *testing.T) {
	day := time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC)
	from := time.Date(2024, 1, 2, 10, 20, 30, 0, time.UTC)
	until := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	at := time.Date(2023, 11, 14, 22, 13, 20, 0, time.UTC)
	c := retrieve.Candidates{
		Raw: []retrieve.RawItem{
			{Span: span(1), Text: "known", Role: "user", Time: retrieve.SourceTime{At: &at, Precision: model.PrecisionInstant}},
			{Span: span(2), Text: "unknown time", Role: "assistant"},
		},
		Memory: []retrieve.MemoryItem{
			{Ref: memRef(1), Text: "day", Status: "active", Basis: model.BasisReported, Attribution: model.AttributionUser, RecordKind: "preference",
				Scope: model.Scope{Entities: []string{"ent_secret_a", "ent_secret_b"}}, OccurredAt: &day, OccurredAtPrecision: model.PrecisionDay,
				ValidFrom: &from, ValidFromPrecision: model.PrecisionInstant, ValidUntil: &until},
			{Ref: memRef(2), Text: "global", Status: "disputed", Scope: model.Scope{Global: true}},
			{Ref: memRef(3), Text: "unknown scope", Status: "active"},
		},
	}
	pc, err := retrieve.Pack(retrieve.DefaultH1(), c)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"ent_secret", "evt_", "bel_", "event_id", `"ref"`, "score", "arm", "extractor", "generation", "split", "route"} {
		if strings.Contains(string(pc.Payload), leak) {
			t.Fatalf("payload shows %q: %s", leak, pc.Payload)
		}
	}
	by := map[string]retrieve.WireItem{}
	for _, w := range decode(t, pc).Items {
		by[w.Text] = w
		if w.Kind != "source" && w.Kind != "belief" || !strings.HasPrefix(w.ID, "c") {
			t.Fatalf("shape %+v", w)
		}
	}
	k := by["known"]
	if k.Kind != "source" || k.SourceTime != "2023-11-14T22:13:20Z" || k.SourceTimePrecision != "instant" || k.Role != "user" {
		t.Fatalf("source %+v", k)
	}
	if u := by["unknown time"]; u.SourceTime != "" || u.SourceTimePrecision != "" {
		t.Fatalf("unknown source time must stay absent: %+v", u)
	}
	d := by["day"]
	if d.Kind != "belief" || d.OccurredAt != "2024-03-05" || d.OccurredAtPrecision != "day" || d.ValidFrom != "2024-01-02T10:20:30Z" || d.ValidFromPrecision != "instant" ||
		d.ValidUntil != "" || d.ValidUntilPrecision != "" || d.Attribution != "user" || d.Basis != "reported" || d.Status != "active" || d.RecordKind != "preference" {
		t.Fatalf("belief times %+v", d)
	}
	if d.Scope == nil || d.Scope.Global || len(d.Scope.Entities) != 2 || d.Scope.Entities[0] == d.Scope.Entities[1] {
		t.Fatalf("entity scope %+v", d.Scope)
	}
	if g := by["global"]; g.Scope == nil || !g.Scope.Global || g.Status != "disputed" {
		t.Fatalf("global scope %+v", g)
	}
	if u := by["unknown scope"]; u.Scope != nil {
		t.Fatalf("unknown scope must not be claimed global: %+v", u.Scope)
	}
}

func TestG04RenderTime(t *testing.T) {
	ts := time.Date(2024, 3, 5, 13, 4, 5, 0, time.FixedZone("x", 3*3600))
	for _, c := range []struct {
		p    model.TimePrecision
		want string
		ok   bool
	}{
		{model.PrecisionDay, "2024-03-05", true},
		{model.PrecisionInstant, "2024-03-05T10:04:05Z", true},
		{"", "", false},
		{"month", "", false},
	} {
		got, ok := retrieve.RenderTime(ts, c.p)
		if got != c.want || ok != c.ok {
			t.Errorf("precision %q: %q %v", c.p, got, ok)
		}
	}
}

func TestG05EmptyReasonsAreDistinct(t *testing.T) {
	big := strings.Repeat("я", 9000)
	cases := []struct {
		name string
		c    retrieve.Candidates
		want retrieve.EmptyReason
	}{
		{"nothing found", retrieve.Candidates{}, retrieve.ReasonNoMatches},
		{"everything oversized", retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, big)}}, retrieve.ReasonAllBudgetDropped},
		{"partial route", retrieve.Candidates{Routes: []retrieve.RouteStatus{{Route: "search", Status: "partial", Partial: true, Limit: "budget"}}}, retrieve.ReasonPartialEmpty},
		{"extraction holes", retrieve.Candidates{Holes: 3}, retrieve.ReasonPartialEmpty},
		{"plan unknown", retrieve.Candidates{PlanUnknown: true}, retrieve.ReasonPartialEmpty},
		{"failed route", retrieve.Candidates{Routes: []retrieve.RouteStatus{{Route: "recall", Status: "failed"}}}, retrieve.ReasonRouteFailed},
		{"delivered", retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, "ok")}, Holes: 3}, retrieve.ReasonNone},
	}
	seen := map[retrieve.EmptyReason]bool{}
	for _, tc := range cases {
		pc, err := retrieve.Pack(retrieve.DefaultH1(), tc.c)
		if err != nil || pc.Reason != tc.want {
			t.Errorf("%s: reason %q want %q (%v)", tc.name, pc.Reason, tc.want, err)
		}
		if (tc.want == retrieve.ReasonNone) != (pc.Delivered > 0) {
			t.Errorf("%s: delivered %d", tc.name, pc.Delivered)
		}
		seen[pc.Reason] = true
		if tc.c.Holes > 0 && pc.Diag.Holes != tc.c.Holes || tc.c.PlanUnknown && !pc.Diag.PlanUnknown {
			t.Errorf("%s: diagnostics lost holes/plan_unknown", tc.name)
		}
	}
	if len(seen) != 5 {
		t.Fatalf("reasons collapsed: %v", seen)
	}
}

func TestPackOmitsQueuesOutsideOrder(t *testing.T) {
	p := retrieve.DefaultH1()
	p.PackOrder = []string{"evidence", "raw"}
	c := retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, "raw")}, Memory: []retrieve.MemoryItem{{Ref: memRef(1), Text: "belief-not-delivered"}}, Evidence: []retrieve.EvidenceItem{{Span: span(2), Text: "evidence"}}}
	pc, err := retrieve.Pack(p, c)
	if err != nil {
		t.Fatal(err)
	}
	items := decode(t, pc).Items
	if len(items) != 2 || items[0].Text != "evidence" || items[1].Text != "raw" {
		t.Fatalf("packed %s", pc.Payload)
	}
}
