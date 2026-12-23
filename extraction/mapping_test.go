package extraction

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

func winWith(occ *time.Time, zone string) model.WindowRef {
	return model.WindowRef{Slices: []model.WindowSlice{{Alias: "a", EventID: "ev", EventRevision: 3, OccurredAt: occ, Zone: zone, Role: "user"}}}
}

func TestNormalizeTimeTable(t *testing.T) {
	at := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return &v
	}
	off := func(n int64) ItemTime {
		return ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("a"), OffsetDays: ptr(n)}
	}
	cases := []struct {
		name      string
		field     string
		it        ItemTime
		win       model.WindowRef
		wantTime  string // RFC3339 UTC or "" for nil
		precision model.TimePrecision
		method    string
		normPrec  string
		notes     []model.ReasonCode
		invalid   bool
	}{
		{"unknown", "occurred_at", ItemTime{Kind: TimeUnknown}, winWith(nil, ""), "", "", TimeUnknown, "unknown", nil, false},
		{"message_time is the event instant", "occurred_at", ItemTime{Kind: TimeMessage, Anchor: ptr("a")}, winWith(at("2026-03-05T10:11:12+03:00"), ""),
			"2026-03-05T07:11:12Z", model.PrecisionInstant, TimeMessage, "instant", nil, false},
		{"message_time anchor without time", "occurred_at", ItemTime{Kind: TimeMessage, Anchor: ptr("a")}, winWith(nil, ""), "", "", TimeUnknown, "unknown",
			[]model.ReasonCode{model.ReasonTimeAnchorUnknown}, false},
		{"message_time for valid_from is invalid", "valid_from", ItemTime{Kind: TimeMessage, Anchor: ptr("a")}, winWith(at("2026-03-05T10:00:00Z"), ""), "", "", "", "", nil, true},
		{"stated_date is a day", "valid_from", ItemTime{Kind: TimeStatedDate, Date: ptr("2025-12-31")}, winWith(nil, ""),
			"2025-12-31T00:00:00Z", model.PrecisionDay, TimeStatedDate, "day", nil, false},
		{"stated_date needs no zone or anchor", "occurred_at", ItemTime{Kind: TimeStatedDate, Date: ptr("2024-02-29")}, winWith(nil, ""),
			"2024-02-29T00:00:00Z", model.PrecisionDay, TimeStatedDate, "day", nil, false},
		{"stated_date impossible day", "occurred_at", ItemTime{Kind: TimeStatedDate, Date: ptr("2025-02-29")}, winWith(nil, ""), "", "", "", "", nil, true},
		{"offset +1 in Moscow: anchor is already the next UTC day", "occurred_at", off(1), winWith(at("2026-03-28T21:30:00Z"), "Europe/Moscow"),
			"2026-03-30T00:00:00Z", model.PrecisionDay, TimeAnchorOffsetDays, "day", nil, false},
		{"offset -1 in Moscow near midnight", "valid_from", off(-1), winWith(at("2026-03-28T21:30:00Z"), "Europe/Moscow"),
			"2026-03-28T00:00:00Z", model.PrecisionDay, TimeAnchorOffsetDays, "day", nil, false},
		{"offset 0 is the anchor's local date", "occurred_at", off(0), winWith(at("2026-03-28T21:30:00Z"), "Europe/Moscow"),
			"2026-03-29T00:00:00Z", model.PrecisionDay, TimeAnchorOffsetDays, "day", nil, false},
		{"calendar day across the Berlin DST change (not +24h)", "occurred_at", off(1), winWith(at("2026-03-28T23:30:00+01:00"), "Europe/Berlin"),
			"2026-03-29T00:00:00Z", model.PrecisionDay, TimeAnchorOffsetDays, "day", nil, false},
		{"seven days across the DST change", "occurred_at", off(7), winWith(at("2026-03-28T23:30:00+01:00"), "Europe/Berlin"),
			"2026-04-04T00:00:00Z", model.PrecisionDay, TimeAnchorOffsetDays, "day", nil, false},
		{"month and year rollover", "occurred_at", off(1), winWith(at("2025-12-31T10:00:00Z"), "UTC"),
			"2026-01-01T00:00:00Z", model.PrecisionDay, TimeAnchorOffsetDays, "day", nil, false},
		{"leap day", "occurred_at", off(1), winWith(at("2024-02-28T10:00:00Z"), "UTC"),
			"2024-02-29T00:00:00Z", model.PrecisionDay, TimeAnchorOffsetDays, "day", nil, false},
		{"unknown zone is never invented", "occurred_at", off(1), winWith(at("2026-03-28T21:30:00Z"), ""), "", "", TimeUnknown, "unknown",
			[]model.ReasonCode{model.ReasonTimeZoneUnknown}, false},
		{"unloadable zone is unknown too", "occurred_at", off(1), winWith(at("2026-03-28T21:30:00Z"), "Mars/Olympus"), "", "", TimeUnknown, "unknown",
			[]model.ReasonCode{model.ReasonTimeZoneUnknown}, false},
		{"offset anchor without a time", "occurred_at", off(1), winWith(nil, "Europe/Moscow"), "", "", TimeUnknown, "unknown",
			[]model.ReasonCode{model.ReasonTimeAnchorUnknown}, false},
		{"anchor alias not in window", "occurred_at", ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("zzz"), OffsetDays: ptr(int64(1))}, winWith(at("2026-03-28T21:30:00Z"), "UTC"), "", "", "", "", nil, true},
		{"offset out of range", "occurred_at", off(3661), winWith(at("2026-03-28T21:30:00Z"), "UTC"), "", "", "", "", nil, true},
	}
	for _, c := range cases {
		r, err := NormalizeTime(c.field, c.it, c.win)
		if c.invalid {
			if err == nil {
				t.Errorf("%s: accepted", c.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		got := ""
		if r.Time != nil {
			got = r.Time.UTC().Format(time.RFC3339)
			if r.Time.Location() != time.UTC {
				t.Errorf("%s: time is not in UTC", c.name)
			}
		}
		if got != c.wantTime || r.Precision != c.precision || r.Norm.Method != c.method || r.Norm.Precision != c.normPrec || fmt.Sprint(r.Notes) != fmt.Sprint(c.notes) {
			t.Errorf("%s: time=%q prec=%q method=%q normprec=%q notes=%v", c.name, got, r.Precision, r.Norm.Method, r.Norm.Precision, r.Notes)
		}
		if r.Time == nil && r.Precision != "" {
			t.Errorf("%s: precision without a time", c.name)
		}
		if r.Time != nil && r.Precision == model.PrecisionDay && (r.Time.Hour() != 0 || r.Time.Minute() != 0 || r.Time.Second() != 0) {
			t.Errorf("%s: day is not encoded at midnight Z", c.name)
		}
		if r.Norm.Field != c.field {
			t.Errorf("%s: field %q", c.name, r.Norm.Field)
		}
	}
	if _, err := NormalizeTime("valid_until", ItemTime{Kind: TimeUnknown}, model.WindowRef{}); err == nil {
		t.Fatal("valid_until is never produced")
	}
	// a +24h shift would give a different date than the calendar rule
	naive := e1Time.Add(24 * time.Hour).UTC().Format("2006-01-02")
	r, _ := NormalizeTime("occurred_at", ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e1#1/0"), OffsetDays: ptr(int64(1))}, testWindow())
	if naive == r.Time.Format("2006-01-02") {
		t.Fatalf("test fixture does not distinguish calendar days from +24h: %s", naive)
	}
	// provenance names the anchor event revision and the zone
	if r.Norm.AnchorEventID != "e1" || r.Norm.AnchorRevision != 1 || r.Norm.Zone != "Europe/Moscow" {
		t.Fatalf("provenance %+v", r.Norm)
	}
}

func TestResolveEvidenceTable(t *testing.T) {
	w := testWindow()
	read := testReader(testTexts())
	i1 := func(q string) int { return strings.Index(textE1, q) }
	span := func(ev string, rev int64, part, start, end int, sha string) model.EvidenceRef {
		return model.EvidenceRef{Span: &model.SpanRef{EventID: ev, Revision: rev, PartIndex: part, Start: start, End: end, PartSHA256: sha}}
	}
	cases := []struct {
		name  string
		ev    []ItemEvidence
		cause model.ReasonCode
		want  []model.EvidenceRef
	}{
		{"single quote", []ItemEvidence{{"e1#1/0", "Berlin"}}, "", []model.EvidenceRef{span("e1", 1, 0, i1("Berlin"), i1("Berlin")+6, sh("p-e1"))}},
		{"shifted slice gives absolute offsets", []ItemEvidence{{"e2#1/0@6-43", "my cat"}}, "",
			[]model.EvidenceRef{span("e2", 1, 0, 6+strings.Index(partE2[6:43], "my cat"), 6+strings.Index(partE2[6:43], "my cat")+6, sh("p-e2"))}},
		{"revision and part index come from the slice", []ItemEvidence{{"e3#2/1", "and"}}, "", []model.EvidenceRef{span("e3", 2, 1, 3, 6, sh("p-e3"))}},
		{"no occurrence", []ItemEvidence{{"e1#1/0", "Paris"}}, model.ReasonQuoteNotFound, nil},
		{"case differs: no normalization", []ItemEvidence{{"e1#1/0", "berlin"}}, model.ReasonQuoteNotFound, nil},
		{"ambiguous", []ItemEvidence{{"e3#2/1", "aa"}}, model.ReasonQuoteAmbiguous, nil},
		{"overlapping occurrences are ambiguous", []ItemEvidence{{"e3#2/1", "aa"}}, model.ReasonQuoteAmbiguous, nil},
		{"unknown alias", []ItemEvidence{{"nope", "x"}}, model.ReasonItemUnknownAlias, nil},
		{"quote lies outside the slice", []ItemEvidence{{"e2#1/0@6-43", "abcde"}}, model.ReasonQuoteNotFound, nil},
		{"quote in the part but after the slice end", []ItemEvidence{{"e2#1/0@6-43", "likes fish"}}, model.ReasonQuoteNotFound, nil},
		{"one of two quotes missing rejects the set (Q6)", []ItemEvidence{{"e1#1/0", "Berlin"}, {"e1#1/0", "Paris"}}, model.ReasonQuoteNotFound, nil},
		{"first failure code is kept", []ItemEvidence{{"nope", "x"}, {"e1#1/0", "Paris"}}, model.ReasonItemUnknownAlias, nil},
		{"exact duplicate spans collapse, order kept", []ItemEvidence{{"e1#1/0", "Berlin"}, {"e3#2/1", "!"}, {"e1#1/0", "Berlin"}}, "",
			[]model.EvidenceRef{span("e1", 1, 0, i1("Berlin"), i1("Berlin")+6, sh("p-e1")), span("e3", 2, 1, 10, 11, sh("p-e3"))}},
		{"two different spans of one slice stay two", []ItemEvidence{{"e1#1/0", "Berlin"}, {"e1#1/0", "last week"}}, "",
			[]model.EvidenceRef{span("e1", 1, 0, i1("Berlin"), i1("Berlin")+6, sh("p-e1")), span("e1", 1, 0, i1("last week"), i1("last week")+9, sh("p-e1"))}},
		{"multibyte quote absent", []ItemEvidence{{"e1#1/0", "й"}}, model.ReasonQuoteNotFound, nil},
	}
	for _, c := range cases {
		r, err := ResolveEvidence(w, c.ev, read, model.ResolverExactVersion)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if r.Cause != c.cause {
			t.Errorf("%s: cause %q want %q", c.name, r.Cause, c.cause)
			continue
		}
		if len(r.Refs) != len(c.want) {
			t.Errorf("%s: %d refs want %d", c.name, len(r.Refs), len(c.want))
			continue
		}
		for i := range c.want {
			if *r.Refs[i].Span != *c.want[i].Span {
				t.Errorf("%s: ref %d = %+v want %+v", c.name, i, *r.Refs[i].Span, *c.want[i].Span)
			}
		}
		for _, e := range r.Refs { // every ref must extract exactly its quote from the slice text
			if err := e.Span.ValidateShape(); err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		}
	}
	// the absolute span extracts the quote from the WHOLE part
	r, _ := ResolveEvidence(w, []ItemEvidence{{"e2#1/0@6-43", "called Mia"}}, read, model.ResolverExactVersion)
	sp := *r.Refs[0].Span
	sp.PartSHA256 = ""
	got, err := sp.Extract([]model.Part{{Kind: "text", Text: partE2}})
	if err != nil || got != "called Mia" {
		t.Fatalf("absolute offsets: %q %v", got, err)
	}
}

func TestResolveEvidenceSourceChange(t *testing.T) {
	w := testWindow()
	conflict := func(model.WindowSlice) ([]byte, error) {
		return nil, fmt.Errorf("part digest differs: %w", model.ErrConflict)
	}
	short := func(model.WindowSlice) ([]byte, error) { return []byte("x"), nil }
	other := func(model.WindowSlice) ([]byte, error) { return nil, errors.New("disk on fire") }
	badutf := func(s model.WindowSlice) ([]byte, error) { return []byte(strings.Repeat("\xff", s.End-s.Start)), nil }
	for name, rd := range map[string]SliceReader{"conflict": conflict, "wrong length": short, "invalid utf8": badutf} {
		_, err := ResolveEvidence(w, []ItemEvidence{{"e1#1/0", "Berlin"}}, rd, model.ResolverExactVersion)
		var se *model.StaleError
		if !errors.As(err, &se) || se.Reason != model.ReasonGuardSourceChanged || !errors.Is(err, model.ErrStale) {
			t.Errorf("%s: %v (must be guard_source_changed, not quote_not_found)", name, err)
		}
	}
	if _, err := ResolveEvidence(w, []ItemEvidence{{"e1#1/0", "Berlin"}}, other, model.ResolverExactVersion); err == nil || errors.Is(err, model.ErrStale) {
		t.Errorf("a plain read error must surface as is: %v", err)
	}
	// an unknown alias never calls the reader
	called := false
	if _, err := ResolveEvidence(w, []ItemEvidence{{"nope", "x"}}, func(model.WindowSlice) ([]byte, error) { called = true; return nil, nil }, model.ResolverExactVersion); err != nil || called {
		t.Fatal("unknown alias read the source")
	}
}

func TestMapOutputFieldMapping(t *testing.T) {
	p := params()
	it := baseItem("i1", ItemEvidence{"e1#1/0", "Berlin"}, ItemEvidence{"e1#1/0", "like it"})
	it.Lang = ptr("ru")
	it.Basis = "inferred"
	it.RecordKind = model.RecordPreference
	it.Scope = ItemScope{Kind: "global"}
	it.OccurredAt = ItemTime{Kind: TimeMessage, Anchor: ptr("e1#1/0")}
	it.ValidFrom = ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("e1#1/0"), OffsetDays: ptr(int64(1))}
	m, err := MapOutput(out(it), p)
	if err != nil {
		t.Fatal(err)
	}
	if m.State != OutputMapped || len(m.Items) != 1 || m.Items[0].Member == nil {
		t.Fatalf("%+v", m)
	}
	mem := m.Items[0].Member
	w := mem.Write
	if w.ID != "" || w.ExpectedRevision != 0 || w.RequestID != "" || w.SpaceID != "sp" || len(w.Supersedes) != 0 || len(w.Acknowledges) != 0 || len(w.Premises) != 0 || w.Confidence != nil || w.ValidUntil != nil {
		t.Fatalf("not a symbolic fresh write: %+v", w)
	}
	if w.Statement != "stmt i1" || w.StatementLang != "ru" || w.RecordKind != model.RecordPreference || w.Basis != model.BasisInferred || w.Status != model.StatusActive || mem.Status != model.PlanStatusActive {
		t.Fatalf("fields %+v", w)
	}
	if w.Attribution != model.AttributionUser || !w.Scope.Global || w.Scope.Note != "" || len(w.HomeContexts) != 1 || w.HomeContexts[0] != "ctx-conv1" {
		t.Fatalf("attribution/scope/home %+v", w)
	}
	if want := "extraction/1 work=" + sh("work") + " epoch=1 item=i1"; w.Reason != want {
		t.Fatalf("reason %q want %q", w.Reason, want)
	}
	if w.OccurredAt == nil || !w.OccurredAt.Equal(e1Time) || w.OccurredAtPrecision != model.PrecisionInstant {
		t.Fatalf("occurred_at %v %q", w.OccurredAt, w.OccurredAtPrecision)
	}
	if w.ValidFrom == nil || w.ValidFrom.Format(time.RFC3339) != "2026-03-30T00:00:00Z" || w.ValidFromPrecision != model.PrecisionDay {
		t.Fatalf("valid_from %v %q", w.ValidFrom, w.ValidFromPrecision)
	}
	if len(w.Evidence) != 2 || w.Evidence[0].Span == nil || w.Evidence[0].Event != nil {
		t.Fatalf("evidence %+v", w.Evidence)
	}
	if mem.Key != (model.MemberKey{WorkKey: sh("work"), Epoch: 1, Kind: "write", Local: "i1"}) {
		t.Fatalf("key %+v", mem.Key)
	}
	if len(m.Items[0].Norms) != 2 || m.Items[0].Norms[0].Field != "occurred_at" || m.Items[0].Norms[1].Field != "valid_from" || len(m.Items[0].Spans) != 2 {
		t.Fatalf("provenance %+v", m.Items[0])
	}
	if err := w.Validate(); err != nil {
		t.Fatal(err)
	}
	// a message_time never becomes valid_from; the two times are independent
	if w.ValidFrom.Equal(*w.OccurredAt) {
		t.Fatal("valid_from copied occurred_at")
	}
}

func TestMapOutputAttributionScopeLang(t *testing.T) {
	cases := []struct {
		name  string
		f     func(*ExtractionItem)
		attr  model.Attribution
		scope model.Scope
		lang  string
		notes []model.ReasonCode
	}{
		{"user", func(*ExtractionItem) {}, model.AttributionUser, model.Scope{}, "", nil},
		{"assistant", func(i *ExtractionItem) { i.Actor = "assistant"; i.Evidence = []ItemEvidence{{"e2#1/0@6-43", "my cat"}} }, model.AttributionAssistant, model.Scope{}, "", nil},
		{"other maps to unknown, never user", func(i *ExtractionItem) { i.Actor = "other" }, model.AttributionUnknown, model.Scope{}, "", nil},
		{"unknown scope with note", func(i *ExtractionItem) { i.Scope = ItemScope{Kind: "unknown", Note: ptr("at work")} }, model.AttributionUser, model.Scope{Note: "at work"}, "", nil},
		{"zero scope is unknown, not global", func(i *ExtractionItem) { i.Scope = ItemScope{Kind: "unknown"} }, model.AttributionUser, model.Scope{}, "", nil},
		{"lang good", func(i *ExtractionItem) { i.Lang = ptr("en-GB") }, model.AttributionUser, model.Scope{}, "en-GB", nil},
		{"lang null", func(i *ExtractionItem) { i.Lang = nil }, model.AttributionUser, model.Scope{}, "", nil},
		{"lang invalid is dropped and counted", func(i *ExtractionItem) { i.Lang = ptr("1x") }, model.AttributionUser, model.Scope{}, "", []model.ReasonCode{model.ReasonLangDropped}},
		{"lang with space is dropped", func(i *ExtractionItem) { i.Lang = ptr("en us") }, model.AttributionUser, model.Scope{}, "", []model.ReasonCode{model.ReasonLangDropped}},
	}
	for _, c := range cases {
		it := baseItem("i1")
		c.f(&it)
		m, err := MapOutput(out(it), params())
		if err != nil || m.Items[0].Member == nil {
			t.Errorf("%s: %v %+v", c.name, err, m.Items[0].Verdict)
			continue
		}
		w := m.Items[0].Member.Write
		if w.Attribution != c.attr || fmt.Sprint(w.Scope) != fmt.Sprint(c.scope) || w.StatementLang != c.lang {
			t.Errorf("%s: %+v", c.name, w)
		}
		for _, n := range c.notes {
			if m.Counts[n] != 1 {
				t.Errorf("%s: counts %v", c.name, m.Counts)
			}
		}
		if len(c.notes) == 0 && len(m.Counts) != 0 {
			t.Errorf("%s: unexpected counts %v", c.name, m.Counts)
		}
	}
}

func TestMapOutputStates(t *testing.T) {
	bad := baseItem("i1", ItemEvidence{"e1#1/0", "Paris"})
	cases := []struct {
		name     string
		o        ExtractionOutput
		state    string
		rejected int
		counts   map[model.ReasonCode]int
	}{
		{"empty valid output is not a failure", out(), OutputEmpty, 0, map[model.ReasonCode]int{}},
		{"all rejected is not empty", out(bad), OutputAllRejected, 1, map[model.ReasonCode]int{model.ReasonEvidenceUnresolved: 1}},
		{"partially rejected is mapped", out(bad, baseItem("i2")), OutputMapped, 1, map[model.ReasonCode]int{model.ReasonEvidenceUnresolved: 1}},
		{"two rejections of one reason are counted", out(bad, func() ExtractionItem { i := bad; i.LocalID = "i2"; return i }()), OutputAllRejected, 2, map[model.ReasonCode]int{model.ReasonEvidenceUnresolved: 2}},
	}
	for _, c := range cases {
		m, err := MapOutput(c.o, params())
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if m.State != c.state || m.Rejected() != c.rejected || fmt.Sprint(m.Counts) != fmt.Sprint(c.counts) {
			t.Errorf("%s: state=%s rejected=%d counts=%v", c.name, m.State, m.Rejected(), m.Counts)
		}
		if got := len(m.Members()); got != len(c.o.Items)-c.rejected {
			t.Errorf("%s: %d members", c.name, got)
		}
	}
	m, _ := MapOutput(out(bad), params())
	if m.EvidenceCauses[model.ReasonQuoteNotFound] != 1 {
		t.Fatalf("original code behind evidence_unresolved lost: %v", m.EvidenceCauses)
	}
}

func TestMapOutputQ6TwoQuotes(t *testing.T) {
	it := baseItem("i1", ItemEvidence{"e1#1/0", "Berlin"}, ItemEvidence{"e1#1/0", "Paris"})
	m, err := MapOutput(out(it, baseItem("i2")), params())
	if err != nil {
		t.Fatal(err)
	}
	if m.Items[0].Member != nil || m.Items[0].Verdict.Reason != model.ReasonEvidenceUnresolved || m.Items[0].Verdict.Cause != model.ReasonQuoteNotFound {
		t.Fatalf("item with one unresolved quote must be rejected: %+v", m.Items[0].Verdict)
	}
	if m.Items[1].Member == nil {
		t.Fatal("other items are unaffected")
	}
}

func TestMapOutputSupersedesGroups(t *testing.T) {
	hint := func(id, h string) ExtractionItem {
		it := baseItem(id, ItemEvidence{"e1#1/0", "last week"})
		it.SupersedesHint = ptr(h)
		return it
	}
	t.Run("accepted successor hides the predecessor", func(t *testing.T) {
		m, err := MapOutput(out(baseItem("a"), hint("b", "a")), params())
		if err != nil {
			t.Fatal(err)
		}
		a, b := m.Items[0].Member, m.Items[1].Member
		if a.Status != model.PlanStatusSuperseded || a.Write.Status != model.StatusSuperseded || b.Status != model.PlanStatusActive {
			t.Fatalf("statuses %q %q", a.Status, b.Status)
		}
		if len(b.SupersedesKeys) != 1 || b.SupersedesKeys[0] != a.Key || len(b.Write.Supersedes) != 0 {
			t.Fatalf("symbolic supersedes %+v", b.SupersedesKeys)
		}
		plan := model.ApplyPlan{Version: model.ApplyPlanVersion, Kind: model.PlanGroup, SpaceID: "sp", Principal: "alice", ConfigID: sh("cfg"),
			Outputs: []model.PlanOutput{{WorkKey: sh("work"), Epoch: 1, OutputSHA256: sh("out")}}, Members: m.Members()}
		if err := plan.Validate(); err != nil {
			t.Fatalf("mapped group is not a valid plan: %v", err)
		}
	})
	t.Run("rejected successor leaves the predecessor active", func(t *testing.T) {
		b := hint("b", "a")
		b.Evidence = []ItemEvidence{{"e1#1/0", "Paris"}}
		m, err := MapOutput(out(baseItem("a"), b), params())
		if err != nil {
			t.Fatal(err)
		}
		if m.Items[0].Member == nil || m.Items[0].Member.Status != model.PlanStatusActive || m.Items[1].Member != nil {
			t.Fatalf("A must stay active when B is rejected before intent: %+v", m.Items)
		}
	})
	t.Run("rejected predecessor rejects the dependent after resolution", func(t *testing.T) {
		a := baseItem("a", ItemEvidence{"e1#1/0", "Paris"})
		m, err := MapOutput(out(a, hint("b", "a"), hint("c", "b")), params())
		if err != nil {
			t.Fatal(err)
		}
		if m.Items[0].Verdict.Reason != model.ReasonEvidenceUnresolved || m.Items[1].Verdict.Reason != model.ReasonSupersedesPredecessorRejected || m.Items[2].Verdict.Reason != model.ReasonSupersedesPredecessorRejected {
			t.Fatalf("%v %v %v", m.Items[0].Verdict.Reason, m.Items[1].Verdict.Reason, m.Items[2].Verdict.Reason)
		}
		if m.State != OutputAllRejected {
			t.Fatalf("state %s", m.State)
		}
	})
	t.Run("chain: middle is superseded and itself supersedes", func(t *testing.T) {
		m, err := MapOutput(out(baseItem("a"), hint("b", "a"), hint("c", "b")), params())
		if err != nil {
			t.Fatal(err)
		}
		st := []string{m.Items[0].Member.Status, m.Items[1].Member.Status, m.Items[2].Member.Status}
		if fmt.Sprint(st) != "[superseded superseded active]" || len(m.Items[1].Member.SupersedesKeys) != 1 {
			t.Fatalf("%v", st)
		}
	})
	t.Run("write-validate failure is a rejection, not an error", func(t *testing.T) {
		pp := params()
		pp.WorkKey = strings.Repeat("w", model.MaxReasonBytes+1) // the Reason line then exceeds the write limit
		m, err := MapOutput(out(baseItem("a")), pp)
		if err != nil {
			t.Fatal(err)
		}
		if m.Items[0].Verdict.Reason != model.ReasonWriteValidateFailed || m.State != OutputAllRejected {
			t.Fatalf("%v %s", m.Items[0].Verdict.Reason, m.State)
		}
	})
}

func TestMapOutputErrors(t *testing.T) {
	p := params()
	for name, f := range map[string]func(*MapParams){
		"no space": func(p *MapParams) { p.SpaceID = "" }, "no work": func(p *MapParams) { p.WorkKey = "" },
		"epoch 0": func(p *MapParams) { p.Epoch = 0 }, "no reader": func(p *MapParams) { p.Read = nil },
	} {
		q := p
		f(&q)
		if _, err := MapOutput(out(), q); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var oe *OutputError
	if _, err := MapOutput(ExtractionOutput{SchemaVersion: "x"}, p); !errors.As(err, &oe) {
		t.Fatalf("schema errors must surface as OutputError: %v", err)
	}
	q := p
	q.Read = func(model.WindowSlice) ([]byte, error) { return nil, fmt.Errorf("x: %w", model.ErrConflict) }
	if _, err := MapOutput(out(baseItem("i1")), q); !errors.Is(err, model.ErrStale) {
		t.Fatalf("source change must be stale: %v", err)
	}
	// an unchanged-input rerun gives identical members (determinism)
	a, _ := MapOutput(out(baseItem("i1"), baseItem("i2")), p)
	b, _ := MapOutput(out(baseItem("i1"), baseItem("i2")), p)
	plan := func(m MappedOutput) string {
		return model.ApplyPlan{Version: model.ApplyPlanVersion, Kind: model.PlanGroup, SpaceID: "sp", Principal: "alice", ConfigID: sh("cfg"),
			Outputs: []model.PlanOutput{{WorkKey: sh("work"), Epoch: 1, OutputSHA256: sh("out")}}, Members: m.Members()}.SHA256()
	}
	if plan(a) != plan(b) {
		t.Fatal("mapping is not deterministic")
	}
}
