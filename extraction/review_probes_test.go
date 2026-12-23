package extraction_test

import (
	"crypto/sha256"
	"fmt"
	"math"
	"testing"

	x "github.com/YegorMy/minerva/extraction"
	m "github.com/YegorMy/minerva/model"
)

func h(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func pair() (m.ApplyPlan, m.ApplyGuard) {
	ref := m.MemoryRef{Kind: m.RefBelief, ID: "belief-old", Revision: 1}
	p := m.ApplyPlan{Version: m.ApplyPlanVersion, Kind: m.PlanReplacement, SpaceID: "sp", Principal: "alice", ConfigID: h("cfg"), OwnershipVersion: 3,
		Retire:  []m.PlanRetire{{Ref: ref, ExpectedRevision: 1, Key: m.MemberKey{WorkKey: h("old"), Epoch: 1, Kind: m.MemberRetire, Local: m.RetireLocal(ref)}}},
		Sources: []m.PlanSource{{ConversationID: "c1", SourceDigest: h("source")}}}
	p.SetID = m.ComputeSetID(p.Outputs, p.Retire)
	g := m.ApplyGuard{Set: m.SetGuard{SpaceID: p.SpaceID, Principal: p.Principal, ConfigID: p.ConfigID, SetID: p.SetID, OwnershipVersion: p.OwnershipVersion,
		Sources: []m.SourceConfirm{{ConversationID: "c1", SourceDigest: h("source"), Status: m.ReadOK}}, Retire: []m.OwnedCAS{{Ref: ref, ExpectedRevision: 1}}}}
	return p, g
}
func TestGuardRejectsForeignSource(t *testing.T) {
	p, g := pair()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := g.CheckCompatible(p); err != nil {
		t.Fatal(err)
	}
	g.Set.Sources = []m.SourceConfirm{{ConversationID: "unrelated", SourceDigest: h("other"), Status: m.ReadOK}}
	if err := g.CheckCompatible(p); err == nil {
		t.Fatal("retire-only guard for unrelated conversation/digest accepted")
	}
}
func TestReactivationRequiresNewEpoch(t *testing.T) {
	cfg := h("cfg")
	wk := m.WorkKey("sp", "alice", "c1", m.WindowKey(h("window")), cfg)
	old := m.OwnershipManifest{ConversationID: "c1", Windows: []m.OwnedWindow{{WorkKey: wk, WindowKey: h("window"), Epoch: 1, Install: m.InstallArchived, Complete: true}}}
	src := m.SourceManifest{ConversationID: "c1", Windows: []m.WindowRef{{Key: m.WindowKey(h("window"))}}}
	proof := &m.ReactivationProof{SeedFrom: m.WorkEpoch{WorkKey: wk, Epoch: 1}, ApplyID: h("committed"), OutputSHA256: h("output"), ArchivedByReplacement: true, NoLaterMovement: true, SameInputs: true, DependenciesAuthorized: true}
	view := m.WorkView{Epoch: 1, Output: m.WorkApplied, Selected: true, Mapped: true, Writes: 1, SizeKnown: true, SizeBytes: 100, Reactivation: proof}
	d := x.PlanReplacement(old, src, cfg, "sp", "alice", map[string]m.WorkView{wk: view}, x.WithReplacementPolicy(true))
	if len(d.Reactivate) != 1 {
		t.Fatalf("missing reactivation: %+v", d)
	}
	if d.Reactivate[0].Action != x.ActionSeed || d.Mode == x.ModeReplacement {
		t.Fatalf("archived epoch 1 selected/mapped yields action=%s mode=%s held=%s", d.Reactivate[0].Action, d.Mode, d.Held)
	}
}
func TestRetirementOfEmptyInstallationHasAPlan(t *testing.T) {
	cfg := h("cfg")
	wk := m.WorkKey("sp", "alice", "c1", m.WindowKey(h("window")), cfg)
	old := m.OwnershipManifest{ConversationID: "c1", Version: 3, Windows: []m.OwnedWindow{{WorkKey: wk, WindowKey: h("window"), Epoch: 1, Install: m.InstallActive, Complete: true, Outcome: m.OutcomeEmptyApplied, ConfigID: cfg}}}
	src := m.SourceManifest{ConversationID: "c1"}
	d := x.PlanReplacement(old, src, cfg, "sp", "alice", map[string]m.WorkView{wk: {SizeKnown: true}}, x.WithReplacementPolicy(true))
	if d.Mode != x.ModeReplacement || len(d.Retired) != 1 || d.Writes != 0 {
		t.Fatalf("fixture: %+v", d)
	}
	_, err := x.NewApplyPlan(m.PlanReplacement, "sp", "alice", cfg, nil, nil, nil, []m.PlanSource{{ConversationID: "c1", SourceDigest: h("empty-source")}}, 3, d.Uninstalls("c1")...)
	if err != nil {
		t.Fatalf("planner requests retirement of committed-empty installation, but symbolic plan cannot represent it: %v", err)
	}
}
func TestRetireBodyAccountingMustBeComplete(t *testing.T) {
	p, g := pair()
	if got := x.CheckReplacementLimits(p, g, nil); got != "held_too_large" {
		t.Fatalf("one retire write, no body size, accepted: %q", got)
	}
}
func TestReplacementByteAdditionCannotOverflow(t *testing.T) {
	p, g := pair()
	if got := x.CheckReplacementLimits(p, g, []int64{math.MaxInt64}); got != "held_too_large" {
		t.Fatalf("MaxInt64 body accepted after wrap: %q (sum=%d)", got, x.ReplacementBytes(p, g, []int64{math.MaxInt64}))
	}
}
func TestBudgetRejectsCorruptNegativeTotals(t *testing.T) {
	l := m.BudgetLimits{Mode: m.BudgetMetered, MaxMeteredPico: m.Cap(100), MaxCallsPerWork: 2}
	if got := l.Admit(m.LedgerTotals{MeteredPicoUSD: -1000}, 0, true, 101); got != "budget_unknown" {
		t.Fatalf("corrupt negative ledger admitted beyond cap: %q", got)
	}
}
func TestRetireHonorsCurrentProtectedWorkView(t *testing.T) {
	cfg := h("cfg")
	kw := func(k string) string { return m.WorkKey("sp", "alice", "c1", m.WindowKey(h(k)), cfg) }
	old := m.OwnershipManifest{ConversationID: "c1", Version: 3, Windows: []m.OwnedWindow{{WorkKey: kw("old"), WindowKey: h("old"), Epoch: 1, Install: m.InstallActive, Complete: true, ConfigID: cfg, Items: []m.OwnedItem{{Ref: m.MemoryRef{Kind: m.RefBelief, ID: "b", Revision: 1}}}}}}
	src := m.SourceManifest{ConversationID: "c1", Windows: []m.WindowRef{{Key: m.WindowKey(h("new"))}}}
	views := map[string]m.WorkView{kw("old"): {Epoch: 1, Install: m.InstallProtected, Complete: true, SizeKnown: true, SizeBytes: 100}, kw("new"): {Epoch: 1, Selected: true, Mapped: true, Writes: 1, SizeKnown: true, SizeBytes: 100}}
	d := x.PlanReplacement(old, src, cfg, "sp", "alice", views, x.WithReplacementPolicy(true))
	if d.Held != m.ReasonHeldProtectedOwned {
		t.Fatalf("current protected retirement ignored: mode=%s held=%s retire_protected=%v", d.Mode, d.Held, d.Retired[0].Protected)
	}
}
func TestBudgetAdditionCannotOverflow(t *testing.T) {
	l := m.BudgetLimits{Mode: m.BudgetMetered, MaxMeteredPico: m.Cap(100), MaxCallsPerWork: 2}
	if got := l.Admit(m.LedgerTotals{MeteredPicoUSD: math.MaxInt64}, 0, true, 1); got == "" {
		t.Fatal("already over-cap ledger plus reservation wraps and admits")
	}
}
