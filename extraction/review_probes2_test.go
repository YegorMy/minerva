package extraction_test

import (
	"crypto/sha256"
	"fmt"
	x "github.com/YegorMy/minerva/extraction"
	m "github.com/YegorMy/minerva/model"
	"testing"
)

func hh(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func TestConfigSwitchCanUninstallPriorConfiguration(t *testing.T) {
	a, b := hh("config-a"), hh("config-b")
	win := m.WindowKey(hh("window"))
	wa, wb := m.WorkKey("sp", "alice", "c1", win, a), m.WorkKey("sp", "alice", "c1", win, b)
	old := m.OwnershipManifest{ConversationID: "c1", Version: 3, Windows: []m.OwnedWindow{{WorkKey: wa, WindowKey: string(win), Epoch: 1, Install: m.InstallActive, Complete: true, Outcome: m.OutcomeEmptyApplied, ConfigID: a}}}
	src := m.SourceManifest{ConversationID: "c1", Windows: []m.WindowRef{{Key: win}}}
	views := map[string]m.WorkView{wa: {Epoch: 1, SizeKnown: true}, wb: {Epoch: 1, Selected: true, Mapped: true, SizeKnown: true}}
	d := x.PlanReplacement(old, src, b, "sp", "alice", views, x.WithReplacementPolicy(true))
	if d.Mode != x.ModeReplacement || len(d.Retired) != 1 || len(d.Fresh) != 1 {
		t.Fatalf("unexpected disposition: %+v", d)
	}
	sources := []m.PlanSource{{ConversationID: "c1", SourceDigest: hh("source")}}
	if _, err := x.NewApplyPlan(m.PlanReplacement, "sp", "alice", a, nil, nil, nil, sources, 3, d.Uninstalls("c1")...); err != nil {
		t.Fatalf("same config control: %v", err)
	}
	_, err := x.NewApplyPlan(m.PlanReplacement, "sp", "alice", b, []m.PlanOutput{{WorkKey: wb, Epoch: 1, OutputSHA256: hh("output")}}, nil, nil, sources, 3, d.Uninstalls("c1")...)
	if err != nil {
		t.Fatalf("config A -> B planned, but prior-config uninstall rejected: %v", err)
	}
}
func TestStaleSeededEpochIsNotReadyToApply(t *testing.T) {
	cfg := hh("cfg")
	win := m.WindowKey(hh("window"))
	wk := m.WorkKey("sp", "alice", "c1", win, cfg)
	from := m.WorkEpoch{WorkKey: wk, Epoch: 1}
	proof := &m.ReactivationProof{SeedFrom: from, ApplyID: hh("committed"), OutputSHA256: hh("output"), ArchivedByReplacement: true, NoLaterMovement: true, SameInputs: true, DependenciesAuthorized: true}
	old := m.OwnershipManifest{ConversationID: "c1", Windows: []m.OwnedWindow{{WorkKey: wk, WindowKey: string(win), Epoch: 1, Install: m.InstallArchived, Complete: true}}}
	src := m.SourceManifest{ConversationID: "c1", Windows: []m.WindowRef{{Key: win}}}
	view := m.WorkView{Epoch: 2, Output: m.WorkStale, Selected: true, Mapped: true, Writes: 1, SizeKnown: true, SizeBytes: 100, Reactivation: proof, SeededFrom: &from, SeededOutputSHA256: proof.OutputSHA256}
	d := x.PlanReplacement(old, src, cfg, "sp", "alice", map[string]m.WorkView{wk: view}, x.WithReplacementPolicy(true))
	if d.Mode == x.ModeReplacement || len(d.Reactivate) != 0 {
		t.Fatalf("stale current epoch released: mode=%s held=%s action=%s", d.Mode, d.Held, d.Reactivate[0].Action)
	}
}

func TestUninstallWithoutOldConfigIsHeldAndRefused(t *testing.T) {
	a, b := hh("config-a"), hh("config-b")
	win := m.WindowKey(hh("window"))
	wa, wb := m.WorkKey("sp", "alice", "c1", win, a), m.WorkKey("sp", "alice", "c1", win, b)
	src := m.SourceManifest{ConversationID: "c1", Windows: []m.WindowRef{{Key: win}}}
	views := map[string]m.WorkView{wa: {Epoch: 1, SizeKnown: true}, wb: {Epoch: 1, Selected: true, Mapped: true, SizeKnown: true}}
	sources := []m.PlanSource{{ConversationID: "c1", SourceDigest: hh("source")}}
	for name, cfg := range map[string]string{"missing": "", "malformed": "xyz"} {
		old := m.OwnershipManifest{ConversationID: "c1", Version: 3, Windows: []m.OwnedWindow{{WorkKey: wa, WindowKey: string(win), Epoch: 1, Install: m.InstallActive, Complete: true, Outcome: m.OutcomeEmptyApplied, ConfigID: cfg}}}
		d := x.PlanReplacement(old, src, b, "sp", "alice", views, x.WithReplacementPolicy(true))
		if len(d.Retired) != 0 || len(d.Holds) != 1 || d.Holds[0].Reason != m.ReasonHeldInstallationIncomplete {
			t.Fatalf("%s old config: window must be held as installation incomplete: %+v", name, d)
		}
	}
	// hand-built uninstalls with a wrong or missing old config are refused by the plan builder
	for name, cfg := range map[string]string{"missing": "", "wrong": b} {
		u := m.PlanUninstall{ConversationID: "c1", WindowKey: string(win), WorkKey: wa, Epoch: 1, ConfigID: cfg}
		if _, err := x.NewApplyPlan(m.PlanReplacement, "sp", "alice", b, nil, nil, nil, sources, 3, u); err == nil {
			t.Fatalf("%s old config accepted", name)
		}
	}
}
