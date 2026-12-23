package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

const canary = "CANARY-STATEMENT-TEXT"

func hex64(c string) string { return strings.Repeat(c, 64) }

func testConfig() model.ExtractionConfig {
	p := runner.Profile{Kind: "fake", Model: "m", ModelRevision: "r", MaxOutputTokens: 100, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}
	return model.ExtractionConfig{Version: model.ConfigVersion, PromptSHA256: hex64("a"), SchemaSHA256: hex64("b"), OutputSchemaVer: "extraction-output/1",
		RunnerProfile: p, RunnerProfileID: model.RunnerProfileDigest(p), SegmentationSpec: hex64("c"), SegmentBytes: 700, WireFormat: model.WireFormatVersion,
		VisibleParts: model.VisiblePartsVersion, MappingVersion: model.MappingVersion, ResolverVersion: model.ResolverVersion, ApplyPolicy: model.ApplyPolicyVersion,
		TimePolicy: model.TimePolicyVersion, TimeBindingSHA256: hex64("d"), SourceNamespace: "ns-1"}
}

func testJob(mode string) model.JobRecord {
	cfg := testConfig()
	b := model.BudgetLimits{Mode: model.BudgetSubscription, MaxCalls: model.Cap(10), MaxCallsPerWork: 2}
	if mode == model.BudgetMetered {
		b = model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(1_000_000), MaxCallsPerWork: 2}
	}
	return model.JobRecord{ID: "job-1", JobSpec: model.JobSpec{SpaceID: "sp", Principal: "pr", Config: cfg, ConfigID: cfg.ID(), Scope: []string{"conv-b", "conv-a", "conv-gone"},
		LedgerID: "ledger-1", PriceTableID: hex64("e"), Budget: b}}
}

func work(conv string, ord int, wk string) model.WorkRecord {
	cfg := testConfig()
	w := model.WorkSpec{SpaceID: "sp", Principal: "pr", ConversationID: conv, WindowKey: model.WindowKey(wk), ConfigID: cfg.ID(), Ordinal: ord}
	w.WorkKey = model.WorkKey(w.SpaceID, w.Principal, w.ConversationID, w.WindowKey, w.ConfigID)
	return model.WorkRecord{WorkSpec: w, CurrentEpoch: 1}
}

func window(conv string, ord int, wk string, class model.OutcomeClass, inst *InstallView, d []model.MappingDisposition, p *PrecisionAggregates) WindowSnapshot {
	w := work(conv, ord, wk)
	items, ev := CountDispositions(d)
	return WindowSnapshot{Work: w, Outcome: model.WindowOutcome{WorkEpoch: model.WorkEpoch{WorkKey: w.WorkKey, Epoch: 1}, Class: class, MapperID: "mapper-1", BodyAvailable: p != nil,
		Mapping: &model.MappingRecord{}}, Install: inst, Items: items, Evidence: ev, Precision: p}
}

func twoConversations() JobSnapshot {
	instA := &InstallView{Install: "applied", Outcome: "mapped", Complete: true, UnitsTotal: 2, UnitsCommitted: 2}
	instB := &InstallView{Install: "applied", Outcome: "partial", Complete: true, UnitsTotal: 1, UnitsCommitted: 1}
	return JobSnapshot{SchemaVersion: 9, Job: testJob(model.BudgetSubscription), Ledger: model.LedgerTotals{SubscriptionCalls: 2},
		Windows: []WindowSnapshot{
			window("conv-b", 1, hex64("2"), model.OutcomePartial, instB, []model.MappingDisposition{
				{LocalID: canary, Rejected: false, Notes: []model.ReasonCode{"caveat_x"}},
				{LocalID: "i2", Rejected: true, Reason: model.ReasonEvidenceUnresolved, Cause: "quote_not_found"},
			}, &PrecisionAggregates{ValidFrom: map[string]int{"day": 1}, OccurredAt: map[string]int{"year": 1}}),
			window("conv-a", 1, hex64("1"), model.OutcomeMapped, instA, []model.MappingDisposition{{LocalID: "i1"}, {LocalID: "i2"}},
				&PrecisionAggregates{ValidFrom: map[string]int{"month": 2}, OccurredAt: map[string]int{"day": 1, "unknown": 1}}),
		}}
}

func build(t *testing.T, s JobSnapshot, m ReportMeta) Report {
	t.Helper()
	r, err := BuildReport(s, m)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var meta = ReportMeta{Command: "status", GeneratedAt: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}

func TestC05TwoConversationsHaveOwnIdentitiesAndPrecision(t *testing.T) {
	s := twoConversations()
	s.Job.Scope = []string{"conv-a", "conv-b"}
	r := build(t, s, meta)
	if r.ReportVersion != 1 || r.Command != "status" || r.GeneratedAt != "2026-11-10T12:00:00Z" {
		t.Fatalf("header: %+v", r)
	}
	if len(r.Windows) != 2 || r.Windows[0].ConversationID != "conv-a" || r.Windows[1].ConversationID != "conv-b" {
		t.Fatalf("windows must be sorted by conversation: %+v", r.Windows)
	}
	a, b := r.Windows[0], r.Windows[1]
	if a.WindowKey != hex64("1") || b.WindowKey != hex64("2") || a.WorkKey == b.WorkKey || len(a.WorkKey) != 64 {
		t.Fatalf("identity: %+v %+v", a, b)
	}
	if a.UnitsTotal != 2 || a.UnitsCommitted != 2 || a.Install != "applied" || a.Class != "mapped" || b.Class != "partial" || a.Epoch != 1 {
		t.Fatalf("rows: %+v %+v", a, b)
	}
	c := r.Counts
	if c.ValidFromPrecision["month"] != 2 || c.ValidFromPrecision["day"] != 1 || c.OccurredPrecision["day"] != 1 || c.OccurredPrecision["year"] != 1 || c.OccurredPrecision["unknown"] != 1 {
		t.Fatalf("precision distributions: %+v", c)
	}
	if c.ByClass["mapped"] != 1 || c.ByClass["partial"] != 1 {
		t.Fatalf("by_class: %+v", c.ByClass)
	}
	if c.Items.Accepted != 3 || c.Items.Rejected != 1 || c.Items.ByReason["evidence_unresolved"] != 1 || c.Items.ByCause["quote_not_found"] != 1 || c.Items.Notes["caveat_x"] != 1 {
		t.Fatalf("items: %+v", c.Items)
	}
	if c.EvidenceOutcomes.Resolved != 3 || c.EvidenceOutcomes.Unresolved != 1 || c.EvidenceOutcomes.ByCause["quote_not_found"] != 1 {
		t.Fatalf("evidence outcomes: %+v", c.EvidenceOutcomes)
	}
	if r.Status != "ok" || len(r.Holes) != 0 || c.BodyUnavailable != 0 {
		t.Fatalf("status/holes: %s %+v", r.Status, r.Holes)
	}
	id := r.Identities
	cfg := s.Job.Config
	if id.JobID != "job-1" || id.LedgerID != "ledger-1" || id.ConfigID != cfg.ID() || id.MapperID != "mapper-1" || id.PriceTableID != hex64("e") || id.RunnerProfileID != cfg.RunnerProfileID ||
		id.PromptSHA256 != hex64("a") || id.SchemaSHA256 != hex64("b") || id.TimeBindingSHA256 != hex64("d") || id.SourceNamespace != "ns-1" || id.UserVersion != 9 || id.Versions.SegmentBytes != 700 {
		t.Fatalf("identities: %+v", id)
	}
	if r.Scope.Space != "sp" || len(r.Scope.Conversations) != 2 || len(r.Scope.ScopeSHA256) != 64 || r.Scope.Windows != 2 {
		t.Fatalf("scope: %+v", r.Scope)
	}
}

func TestReportIsPureAndDeterministic(t *testing.T) {
	s1, s2 := twoConversations(), twoConversations()
	// Reverse the window order: the report must not depend on the snapshot ordering.
	s2.Windows[0], s2.Windows[1] = s2.Windows[1], s2.Windows[0]
	a, _ := json.Marshal(build(t, s1, meta))
	b, _ := json.Marshal(build(t, s2, meta))
	if string(a) != string(b) {
		t.Fatalf("not deterministic:\n%s\n%s", a, b)
	}
}

func TestReportNeverCarriesSourceOrDispositionText(t *testing.T) {
	raw, _ := json.Marshal(build(t, twoConversations(), meta))
	if strings.Contains(string(raw), canary) {
		t.Fatal("a disposition local id (which may be model-chosen text) leaked into the report")
	}
	for _, k := range []string{"statement", "prompt\"", "members", "output\""} {
		if strings.Contains(strings.ToLower(string(raw)), k) {
			t.Fatalf("report mentions %s: %s", k, raw)
		}
	}
}

func TestUnavailableBodyIsAHoleWithIdentityNotAZeroDistribution(t *testing.T) {
	s := twoConversations()
	s.Windows[1].Precision = nil // conv-a: mapped, but the body is unavailable or denied
	s.Windows[1].Outcome.BodyAvailable = false
	s.Windows[1].Items, s.Windows[1].Evidence = CountDispositions(nil)
	r := build(t, s, meta)
	if r.Counts.BodyUnavailable != 1 || r.Status != "holes" || len(r.Holes) != 1 {
		t.Fatalf("expected one body hole: %+v", r)
	}
	h := r.Holes[0]
	if h.ConversationID != "conv-a" || h.WorkKey != s.Windows[1].Work.WorkKey || h.Class != "body_unavailable" {
		t.Fatalf("hole identity: %+v", h)
	}
	if r.Counts.ValidFromPrecision["month"] != 0 || r.Counts.ValidFromPrecision["day"] != 1 {
		t.Fatalf("the unavailable window contributed to the distribution: %+v", r.Counts.ValidFromPrecision)
	}
}

func TestHolesCoverFailedUnknownAndSourceLevel(t *testing.T) {
	s := twoConversations()
	s.Windows = append(s.Windows,
		window("conv-a", 2, hex64("3"), model.OutcomeUnknown, nil, nil, nil),
		window("conv-b", 2, hex64("4"), model.OutcomeCancelled, nil, nil, nil),
		window("conv-b", 3, hex64("5"), model.OutcomeMapped, nil, []model.MappingDisposition{{LocalID: "x"}}, &PrecisionAggregates{}), // mapped is not applied
	)
	s.Sources = []SourceHole{{ConversationID: "conv-gone", Status: model.ReadDenied, Reason: "source_denied"}} // no work was ever created
	r := build(t, s, meta)
	if r.Status != "holes" || len(r.Holes) != 4 {
		t.Fatalf("holes: %+v", r.Holes)
	}
	var src *Hole
	classes := map[string]int{}
	for i, h := range r.Holes {
		classes[h.Class]++
		if h.ConversationID == "conv-gone" {
			src = &r.Holes[i]
		}
	}
	if src == nil || src.WorkKey != "" || src.Reason != "source_denied" || classes["unknown"] != 1 || classes["cancelled"] != 1 || classes["not_applied"] != 1 {
		t.Fatalf("hole classes: %+v", r.Holes)
	}
}

func TestSourceHoleAloneGivesHolesStatusEvenWithoutWindows(t *testing.T) {
	s := JobSnapshot{SchemaVersion: 9, Job: testJob(model.BudgetSubscription), Sources: []SourceHole{{ConversationID: "conv-a", Status: model.ReadDenied, Reason: "source_denied"}}}
	r := build(t, s, meta)
	if r.Status != "holes" || len(r.Holes) != 1 || len(r.Windows) != 0 {
		t.Fatalf("a scope of one denied conversation must not look like success: %+v", r)
	}
}

func TestAllRejectedAndEmptyNeedNoWrongInstall(t *testing.T) {
	s := JobSnapshot{SchemaVersion: 9, Job: testJob(model.BudgetSubscription), Windows: []WindowSnapshot{
		window("conv-a", 1, hex64("1"), model.OutcomeAllRejected, nil, []model.MappingDisposition{{LocalID: "i", Rejected: true, Reason: "claim_unsupported"}}, &PrecisionAggregates{}),
		window("conv-b", 1, hex64("2"), model.OutcomeEmpty, &InstallView{Install: "empty_applied", Outcome: "empty", Complete: true, UnitsTotal: 1, UnitsCommitted: 1}, nil, &PrecisionAggregates{}),
	}}
	r := build(t, s, meta)
	// all_rejected installs nothing but is not a terminal success: it stays a hole with its reason.
	if r.Status != "holes" || len(r.Holes) != 1 || r.Holes[0].Class != "all_rejected" || r.Holes[0].Reason != "all_items_rejected" || r.Counts.Items.Rejected != 1 {
		t.Fatalf("%+v", r)
	}
	// An empty window whose marker is not installed yet is a hole: mapped/empty is not applied.
	s.Windows[1].Install = nil
	if r := build(t, s, meta); r.Status != "holes" {
		t.Fatalf("empty without marker must be a hole: %+v", r)
	}
}

func TestLedgerShowsKnownAndUnknownReserveTogether(t *testing.T) {
	s := twoConversations()
	s.Job = testJob(model.BudgetMetered)
	s.Ledger = model.LedgerTotals{MeteredPicoUSD: 300_000, OpenReservedPico: 100_000, UnknownReservedPico: 50_000, UnknownAttempts: 1}
	r := build(t, s, meta)
	l := r.Ledger
	if l.MeteredPico != 300_000 || l.OpenReservePico != 100_000 || l.UnknownReserve != 50_000 || l.UnknownAttempts != 1 {
		t.Fatalf("ledger: %+v", l)
	}
	if l.HeadroomPico == nil || *l.HeadroomPico != 550_000 || l.HeadroomCalls != nil {
		t.Fatalf("headroom = cap - known - open - unknown: %+v", l)
	}
	s.Ledger.MeteredPicoUSD = 2_000_000 // over the cap: never negative
	if r := build(t, s, meta); *r.Ledger.HeadroomPico != 0 {
		t.Fatalf("headroom must not go negative: %+v", r.Ledger)
	}
}

func TestSubscriptionLedgerCountsCallsNotUSD(t *testing.T) {
	r := build(t, twoConversations(), meta)
	l := r.Ledger
	if l.SubscriptionCalls != 2 || l.HeadroomCalls == nil || *l.HeadroomCalls != 8 || l.HeadroomPico != nil || l.Limits.Mode != "subscription" || *l.Limits.MaxCalls != 10 {
		t.Fatalf("%+v", l)
	}
}

func TestFreezeIsDeclaredOnlyAndAbsentWhenNotGiven(t *testing.T) {
	r := build(t, twoConversations(), meta)
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), "freeze") {
		t.Fatalf("freeze must be absent when not declared: %s", raw)
	}
	f := `{"data_sha256":"abc"}`
	m := meta
	m.DeclaredFreeze = &f
	r = build(t, twoConversations(), m)
	if string(r.Identities.Freeze) != f {
		t.Fatalf("freeze echo: %s", r.Identities.Freeze)
	}
	bad := `not json`
	m.DeclaredFreeze = &bad
	if _, err := BuildReport(twoConversations(), m); err == nil {
		t.Fatal("a malformed declared freeze must be refused")
	}
}

func TestBuildReportRejectsInconsistentSnapshots(t *testing.T) {
	s := twoConversations()
	s.Windows[1].Work.WorkKey = s.Windows[0].Work.WorkKey
	if _, err := BuildReport(s, meta); err == nil {
		t.Fatal("duplicate work key")
	}
	if _, err := BuildReport(JobSnapshot{}, meta); err == nil {
		t.Fatal("empty snapshot has no job")
	}
	if _, err := BuildReport(twoConversations(), ReportMeta{Command: "status"}); err == nil {
		t.Fatal("generated_at is required")
	}
	if _, err := BuildReport(twoConversations(), ReportMeta{GeneratedAt: meta.GeneratedAt}); err == nil {
		t.Fatal("command is required")
	}
}

func TestMapperIDIsAllDistinctMappersSorted(t *testing.T) {
	s := twoConversations()
	s.Windows[0].Outcome.MapperID = "zz"
	s.Windows[1].Outcome.MapperID = "aa"
	if got := build(t, s, meta).Identities.MapperID; got != "aa,zz" {
		t.Fatalf("mapper_id %q", got)
	}
}
