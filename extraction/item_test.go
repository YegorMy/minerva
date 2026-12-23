package extraction

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSchemaCompilesAndIsDeterministic(t *testing.T) {
	s, err := CompileOutputSchema()
	if err != nil {
		t.Fatal(err)
	}
	if string(OutputSchema()) != string(OutputSchema()) || string(s.Canonical()) == "" {
		t.Fatal("schema not deterministic")
	}
	if len(OutputSchema()) > runner.MaxSchemaBytes {
		t.Fatal("schema too large")
	}
	for _, banned := range []string{"anyOf", "oneOf", "const", "pattern", "$ref", "minimum", "maximum", "format"} {
		if strings.Contains(string(OutputSchema()), `"`+banned+`"`) {
			t.Fatalf("schema uses %s outside the runner subset", banned)
		}
	}
}

func TestSchemaValidatesExamples(t *testing.T) {
	s, err := CompileOutputSchema()
	if err != nil {
		t.Fatal(err)
	}
	valid := func(o ExtractionOutput) []byte { return mustJSON(t, o) }
	mutate := func(f func(m map[string]any)) []byte {
		var m map[string]any
		json.Unmarshal(valid(out(baseItem("i1"))), &m)
		f(m)
		return mustJSON(t, m)
	}
	item0 := func(m map[string]any) map[string]any { return m["items"].([]any)[0].(map[string]any) }
	long := func(n int) string { return strings.Repeat("я", n) }
	many := make([]ExtractionItem, MaxItems+1)
	for i := range many {
		many[i] = baseItem("i" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	cases := []struct {
		name    string
		content []byte
		ok      bool
	}{
		{"empty output is a valid success", valid(out()), true},
		{"one item", valid(out(baseItem("i1"))), true},
		{"all nullable fields set", valid(out(func() ExtractionItem {
			it := baseItem("i1")
			it.Lang, it.SupersedesHint = ptr("ru"), ptr("i0")
			it.Scope = ItemScope{Kind: "unknown", Note: ptr("note")}
			it.OccurredAt = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e1#1/0"), OffsetDays: ptr(int64(-3))}
			it.ValidFrom = ItemTime{Kind: TimeStatedDate, Date: ptr("2026-01-02")}
			return it
		}())), true},
		{"max items", valid(out(many[:MaxItems]...)), true},
		{"too many items", valid(out(many...)), false},
		{"schema version", mutate(func(m map[string]any) { m["schema_version"] = "extraction-output/2" }), false},
		{"unknown top field", mutate(func(m map[string]any) { m["x"] = 1 }), false},
		{"unknown item field", mutate(func(m map[string]any) { item0(m)["confidence"] = 0.5 }), false},
		{"entity ids are not emitted", mutate(func(m map[string]any) { item0(m)["scope"].(map[string]any)["entity_ids"] = []any{"x"} }), false},
		{"missing required", mutate(func(m map[string]any) { delete(item0(m), "lang") }), false},
		{"basis enum", mutate(func(m map[string]any) { item0(m)["basis"] = "unsupported" }), false},
		{"record kind enum", mutate(func(m map[string]any) { item0(m)["record_kind"] = "summary" }), false},
		{"actor enum", mutate(func(m map[string]any) { item0(m)["actor"] = "third_party" }), false},
		{"scope kind enum", mutate(func(m map[string]any) { item0(m)["scope"].(map[string]any)["kind"] = "entity" }), false},
		{"time kind enum", mutate(func(m map[string]any) { item0(m)["occurred_at"].(map[string]any)["kind"] = "relative" }), false},
		{"no evidence", mutate(func(m map[string]any) { item0(m)["evidence"] = []any{} }), false},
		{"nine evidence", mutate(func(m map[string]any) {
			e := item0(m)["evidence"].([]any)
			for len(e) < 9 {
				e = append(e, e[0])
			}
			item0(m)["evidence"] = e
		}), false},
		{"quote 200 runes", valid(out(baseItem("i1", ItemEvidence{"a", long(200)}))), true},
		{"quote 201 runes", valid(out(baseItem("i1", ItemEvidence{"a", long(201)}))), false},
		{"empty quote", valid(out(baseItem("i1", ItemEvidence{"a", ""}))), false},
		{"statement 1200 runes", mutate(func(m map[string]any) { item0(m)["statement"] = long(1200) }), true},
		{"statement 1201 runes", mutate(func(m map[string]any) { item0(m)["statement"] = long(1201) }), false},
		{"local id 17 runes", mutate(func(m map[string]any) { item0(m)["local_id"] = long(17) }), false},
		{"lang 17 runes", mutate(func(m map[string]any) { item0(m)["lang"] = strings.Repeat("a", 17) }), false},
		{"null statement", mutate(func(m map[string]any) { item0(m)["statement"] = nil }), false},
		{"offset must be integer", mutate(func(m map[string]any) { item0(m)["occurred_at"].(map[string]any)["offset_days"] = 1.5 }), false},
		{"date length", mutate(func(m map[string]any) { item0(m)["valid_from"].(map[string]any)["date"] = "2026-1-2" }), false},
	}
	for _, c := range cases {
		_, code, detail := s.Validate(c.content, 1<<20)
		if (code == "") != c.ok {
			t.Errorf("%s: code=%q detail=%q", c.name, code, detail)
		}
	}
}

func TestDecodeOutputStrict(t *testing.T) {
	good := mustJSON(t, out(baseItem("i1")))
	o, err := DecodeOutput(good)
	if err != nil || len(o.Items) != 1 || o.Items[0].LocalID != "i1" {
		t.Fatalf("%v %+v", err, o)
	}
	for name, b := range map[string]string{
		"unknown field": `{"schema_version":"extraction-output/1","items":[],"x":1}`,
		"trailing":      string(good) + ` {}`,
		"not json":      `nope`,
		"wrong type":    `{"schema_version":1,"items":[]}`,
	} {
		_, err := DecodeOutput([]byte(b))
		var oe *OutputError
		if err == nil || !errors.As(err, &oe) || oe.Reason != model.ReasonSchemaInvalid || !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidateFatalOutputs(t *testing.T) {
	bad := func(f func(*ExtractionItem)) ExtractionOutput {
		it := baseItem("i1")
		f(&it)
		return out(it)
	}
	cases := []struct {
		name  string
		o     ExtractionOutput
		cause model.ReasonCode
	}{
		{"schema version", ExtractionOutput{SchemaVersion: "x"}, ""},
		{"duplicate local id", out(baseItem("i1"), baseItem("i1")), model.ReasonItemDuplicateID},
		{"empty local id", bad(func(i *ExtractionItem) { i.LocalID = "" }), ""},
		{"long local id", bad(func(i *ExtractionItem) { i.LocalID = strings.Repeat("x", 17) }), ""},
		{"unknown basis", bad(func(i *ExtractionItem) { i.Basis = "unsupported" }), ""},
		{"unknown record kind", bad(func(i *ExtractionItem) { i.RecordKind = "x" }), ""},
		{"unknown actor", bad(func(i *ExtractionItem) { i.Actor = "bot" }), ""},
		{"unknown scope kind", bad(func(i *ExtractionItem) { i.Scope.Kind = "entity" }), ""},
		{"unknown time kind", bad(func(i *ExtractionItem) { i.OccurredAt.Kind = "yesterday" }), ""},
		{"empty statement", bad(func(i *ExtractionItem) { i.Statement = "" }), ""},
		{"statement over 1200 runes", bad(func(i *ExtractionItem) { i.Statement = strings.Repeat("x", 1201) }), ""},
		{"no evidence", bad(func(i *ExtractionItem) { i.Evidence = nil }), ""},
		{"nine evidence", bad(func(i *ExtractionItem) {
			for len(i.Evidence) < 9 {
				i.Evidence = append(i.Evidence, i.Evidence[0])
			}
		}), ""},
		{"quote over 200 runes", bad(func(i *ExtractionItem) { i.Evidence[0].Quote = strings.Repeat("q", 201) }), ""},
		{"empty alias", bad(func(i *ExtractionItem) { i.Evidence[0].Alias = "" }), ""},
		{"lang over 16 runes", bad(func(i *ExtractionItem) { i.Lang = ptr(strings.Repeat("a", 17)) }), ""},
		{"scope note empty", bad(func(i *ExtractionItem) { i.Scope.Note = ptr("") }), ""},
		{"scope note over 200", bad(func(i *ExtractionItem) { i.Scope.Note = ptr(strings.Repeat("n", 201)) }), ""},
		{"hint empty", bad(func(i *ExtractionItem) { i.SupersedesHint = ptr("") }), ""},
	}
	for _, c := range cases {
		_, err := c.o.Validate(testWindow())
		var oe *OutputError
		if !errors.As(err, &oe) || oe.Reason != model.ReasonSchemaInvalid || oe.Cause != c.cause || !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	too := make([]ExtractionItem, MaxItems+1)
	for i := range too {
		too[i] = baseItem(strings.Repeat("x", i/26+1) + string(rune('a'+i%26)))
	}
	if _, err := out(too...).Validate(testWindow()); err == nil {
		t.Fatal("41 items accepted")
	}
	if v, err := out().Validate(testWindow()); err != nil || len(v.Verdicts) != 0 {
		t.Fatal("empty output must validate")
	}
}

func TestValidateItemVerdicts(t *testing.T) {
	mk := func(f func(*ExtractionItem)) ExtractionItem {
		it := baseItem("i1")
		f(&it)
		return it
	}
	cases := []struct {
		name  string
		it    ExtractionItem
		want  model.ReasonCode // "" = accepted
		notes []model.ReasonCode
	}{
		{"plain", baseItem("i1"), "", nil},
		{"statement exactly 4800 bytes (1200 four-byte runes)", mk(func(i *ExtractionItem) { i.Statement = strings.Repeat("\U0001F600", 1200) }), "", nil},
		{"statement invalid utf8", mk(func(i *ExtractionItem) { i.Statement = "bad \xff" }), model.ReasonStatementInvalid, nil},
		{"global scope with a note", mk(func(i *ExtractionItem) { i.Scope = ItemScope{Kind: "global", Note: ptr("x")} }), model.ReasonScopeInvalid, nil},
		{"unknown scope with a note", mk(func(i *ExtractionItem) { i.Scope = ItemScope{Kind: "unknown", Note: ptr("x")} }), "", nil},
		{"quote of 200 four-byte runes (800 bytes) passes validation", mk(func(i *ExtractionItem) { i.Evidence[0].Quote = strings.Repeat("\U0001F600", 200) }), "", nil},
		{"quote with invalid utf8", mk(func(i *ExtractionItem) { i.Evidence[0].Quote = "bad \xff" }), model.ReasonEvidenceUnresolved, nil},
		{"actor user on assistant slice", mk(func(i *ExtractionItem) { i.Evidence = []ItemEvidence{{"e2#1/0@6-43", "cat"}} }), model.ReasonActorRoleMismatch, nil},
		{"actor assistant on user slice", mk(func(i *ExtractionItem) { i.Actor = "assistant" }), model.ReasonActorRoleMismatch, nil},
		{"actor user, second slice assistant", mk(func(i *ExtractionItem) { i.Evidence = append(i.Evidence, ItemEvidence{"e2#1/0@6-43", "cat"}) }), model.ReasonActorRoleMismatch, nil},
		{"actor assistant on assistant slice", mk(func(i *ExtractionItem) { i.Actor = "assistant"; i.Evidence = []ItemEvidence{{"e2#1/0@6-43", "cat"}} }), "", nil},
		{"other is not role checked", mk(func(i *ExtractionItem) { i.Actor = "other"; i.Evidence = []ItemEvidence{{"e2#1/0@6-43", "cat"}} }), "", nil},
		{"unknown alias is left to the resolver", mk(func(i *ExtractionItem) { i.Evidence = []ItemEvidence{{"nope", "x"}} }), "", nil},
		{"time unknown with fields", mk(func(i *ExtractionItem) { i.OccurredAt = ItemTime{Kind: TimeUnknown, Date: ptr("2026-01-01")} }), model.ReasonTimeInvalid, nil},
		{"message_time for valid_from", mk(func(i *ExtractionItem) { i.ValidFrom = ItemTime{Kind: TimeMessage, Anchor: ptr("e1#1/0")} }), model.ReasonTimeInvalid, nil},
		{"message_time with a date", mk(func(i *ExtractionItem) {
			i.OccurredAt = ItemTime{Kind: TimeMessage, Anchor: ptr("e1#1/0"), Date: ptr("2026-01-01")}
		}), model.ReasonTimeInvalid, nil},
		{"message_time without anchor", mk(func(i *ExtractionItem) { i.OccurredAt = ItemTime{Kind: TimeMessage} }), model.ReasonTimeInvalid, nil},
		{"stated_date bad", mk(func(i *ExtractionItem) { i.ValidFrom = ItemTime{Kind: TimeStatedDate, Date: ptr("2026-02-30")} }), model.ReasonTimeInvalid, nil},
		{"stated_date without year", mk(func(i *ExtractionItem) { i.ValidFrom = ItemTime{Kind: TimeStatedDate, Date: ptr("02-03")} }), model.ReasonTimeInvalid, nil},
		{"stated_date with an anchor", mk(func(i *ExtractionItem) {
			i.ValidFrom = ItemTime{Kind: TimeStatedDate, Date: ptr("2026-02-03"), Anchor: ptr("e1#1/0")}
		}), model.ReasonTimeInvalid, nil},
		{"stated_date good", mk(func(i *ExtractionItem) { i.ValidFrom = ItemTime{Kind: TimeStatedDate, Date: ptr("2026-02-03")} }), "", nil},
		{"offset without anchor", mk(func(i *ExtractionItem) {
			i.OccurredAt = ItemTime{Kind: TimeAnchorOffsetDays, OffsetDays: ptr(int64(1))}
		}), model.ReasonTimeInvalid, nil},
		{"offset without offset", mk(func(i *ExtractionItem) { i.OccurredAt = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e1#1/0")} }), model.ReasonTimeInvalid, nil},
		{"offset 3661", mk(func(i *ExtractionItem) {
			i.OccurredAt = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e1#1/0"), OffsetDays: ptr(int64(3661))}
		}), model.ReasonTimeInvalid, nil},
		{"offset -3661", mk(func(i *ExtractionItem) {
			i.OccurredAt = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e1#1/0"), OffsetDays: ptr(int64(-3661))}
		}), model.ReasonTimeInvalid, nil},
		{"offset 3660", mk(func(i *ExtractionItem) {
			i.OccurredAt = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e1#1/0"), OffsetDays: ptr(int64(3660))}
		}), "", nil},
		{"anchor not in window", mk(func(i *ExtractionItem) { i.OccurredAt = ItemTime{Kind: TimeMessage, Anchor: ptr("other#1/0")} }), model.ReasonTimeInvalid, nil},
		{"anchor without a time is downgraded", mk(func(i *ExtractionItem) { i.OccurredAt = ItemTime{Kind: TimeMessage, Anchor: ptr("e3#2/1")} }), "", []model.ReasonCode{model.ReasonTimeAnchorUnknown}},
		{"offset anchor without a time", mk(func(i *ExtractionItem) {
			i.ValidFrom = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e3#2/1"), OffsetDays: ptr(int64(1))}
		}), "", []model.ReasonCode{model.ReasonTimeAnchorUnknown}},
		{"offset anchor without a zone", mk(func(i *ExtractionItem) {
			i.OccurredAt = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e4#1/0"), OffsetDays: ptr(int64(1))}
		}), "", []model.ReasonCode{model.ReasonTimeZoneUnknown}},
		{"message_time works without a zone", mk(func(i *ExtractionItem) { i.OccurredAt = ItemTime{Kind: TimeMessage, Anchor: ptr("e4#1/0")} }), "", nil},
	}
	for _, c := range cases {
		v, err := out(c.it).Validate(testWindow())
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		g := v.Verdicts[0]
		if g.Reason != c.want || g.Rejected != (c.want != "") {
			t.Errorf("%s: reason %q rejected=%v", c.name, g.Reason, g.Rejected)
		}
		if !g.Rejected && strings.Join(codes(g.Notes), ",") != strings.Join(codes(c.notes), ",") {
			t.Errorf("%s: notes %v want %v", c.name, g.Notes, c.notes)
		}
		if len(c.notes) > 0 && !g.Rejected && (g.Item.OccurredAt.Kind != TimeUnknown || g.Item.ValidFrom.Kind != TimeUnknown) && c.name != "offset anchor without a time" {
			// downgrade replaces the downgraded field only
			if g.Item.OccurredAt.Kind != TimeUnknown {
				t.Errorf("%s: occurred_at not downgraded: %+v", c.name, g.Item.OccurredAt)
			}
		}
	}
}

func codes(c []model.ReasonCode) []string {
	var s []string
	for _, x := range c {
		s = append(s, string(x))
	}
	return s
}

func TestValidateSupersedesHints(t *testing.T) {
	hint := func(id, h string) ExtractionItem {
		it := baseItem(id)
		it.SupersedesHint = ptr(h)
		return it
	}
	cases := []struct {
		name  string
		items []ExtractionItem
		want  []model.ReasonCode
	}{
		{"earlier item", []ExtractionItem{baseItem("a"), hint("b", "a")}, []model.ReasonCode{"", ""}},
		{"self", []ExtractionItem{hint("a", "a")}, []model.ReasonCode{model.ReasonSupersedesForwardRef}},
		{"forward", []ExtractionItem{hint("a", "b"), baseItem("b")}, []model.ReasonCode{model.ReasonSupersedesForwardRef, ""}},
		{"unknown id", []ExtractionItem{hint("a", "zzz")}, []model.ReasonCode{model.ReasonSupersedesUnknownID}},
		{"hint to a rejected predecessor", []ExtractionItem{func() ExtractionItem { i := baseItem("a"); i.Statement = "\xff"; return i }(), hint("b", "a")},
			[]model.ReasonCode{model.ReasonStatementInvalid, model.ReasonSupersedesPredecessorRejected}},
		{"rejection cascades down a chain", []ExtractionItem{func() ExtractionItem { i := baseItem("a"); i.Statement = "\xff"; return i }(), hint("b", "a"), hint("c", "b")},
			[]model.ReasonCode{model.ReasonStatementInvalid, model.ReasonSupersedesPredecessorRejected, model.ReasonSupersedesPredecessorRejected}},
		{"independent items stay accepted", []ExtractionItem{func() ExtractionItem { i := baseItem("a"); i.Statement = "\xff"; return i }(), baseItem("b")},
			[]model.ReasonCode{model.ReasonStatementInvalid, ""}},
		{"cycle impossible: a->b forward, b->a ok but a rejected", []ExtractionItem{hint("a", "b"), hint("b", "a")},
			[]model.ReasonCode{model.ReasonSupersedesForwardRef, model.ReasonSupersedesPredecessorRejected}},
	}
	for _, c := range cases {
		v, err := out(c.items...).Validate(testWindow())
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		for i, w := range c.want {
			if v.Verdicts[i].Reason != w {
				t.Errorf("%s: item %d reason %q want %q", c.name, i, v.Verdicts[i].Reason, w)
			}
		}
	}
}
