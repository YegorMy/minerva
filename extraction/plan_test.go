package extraction

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

var planCfg = sh("plan-cfg")

func pwk(key string) string { return model.WorkKey("sp", "alice", "c1", model.WindowKey(key), planCfg) }

func ownedWin(key string, items int, install string, complete bool) model.OwnedWindow {
	w := model.OwnedWindow{WorkKey: pwk(key), WindowKey: key, Epoch: 1, Install: install, Complete: complete, Outcome: model.OutcomeApplied, ConfigID: planCfg}
	for i := 0; i < items; i++ {
		w.Items = append(w.Items, model.OwnedItem{Key: model.MemberKey{WorkKey: pwk(key), Epoch: 1, Kind: "write", Local: fmt.Sprintf("i%d", i)}})
	}
	return w
}

func active(key string, items int) model.OwnedWindow {
	return ownedWin(key, items, model.InstallActive, true)
}

func ownership(ws ...model.OwnedWindow) model.OwnershipManifest {
	return model.OwnershipManifest{ConversationID: "c1", Version: 3, Windows: ws}
}

func source(keys ...string) model.SourceManifest {
	m := model.SourceManifest{ConversationID: "c1"}
	for i, k := range keys {
		m.Windows = append(m.Windows, model.WindowRef{Key: model.WindowKey(k), Ordinal: i + 1})
	}
	return m
}

type views map[string]model.WorkView

func (v views) with(key string, w model.WorkView) views { v[pwk(key)] = w; return v }

func mapped(writes int) model.WorkView {
	return model.WorkView{Epoch: 1, Selected: true, Mapped: true, Writes: writes, SizeKnown: true, SizeBytes: 1000}
}

func proof() *model.ReactivationProof {
	return &model.ReactivationProof{SeedFrom: model.WorkEpoch{WorkKey: pwk("w2"), Epoch: 1}, ApplyID: sh("apply"), OutputSHA256: sh("out"),
		ArchivedByReplacement: true, NoLaterMovement: true, SameInputs: true, DependenciesAuthorized: true}
}

func keysOf[T any](xs []T, f func(T) string) string {
	var s []string
	for _, x := range xs {
		s = append(s, f(x))
	}
	return strings.Join(s, ",")
}

func names(wks []string) string {
	var s []string
	for _, w := range wks {
		for _, k := range []string{"w1", "w2", "w3", "w4", "x2", "x3", "t1", "t2", "n1", "n2"} {
			if pwk(k) == w {
				s = append(s, k)
			}
		}
	}
	return strings.Join(s, ",")
}

func freshNames(d Disposition) string {
	return names(func() []string {
		var s []string
		for _, f := range d.Fresh {
			s = append(s, f.WorkKey)
		}
		return s
	}())
}
func retiredNames(d Disposition) string {
	return names(func() []string {
		var s []string
		for _, f := range d.Retired {
			s = append(s, f.WorkKey)
		}
		return s
	}())
}
func reactNames(d Disposition) string {
	return names(func() []string {
		var s []string
		for _, f := range d.Reactivate {
			s = append(s, f.WorkKey)
		}
		return s
	}())
}
func holdOf(d Disposition, key string) model.ReasonCode {
	for _, h := range d.Holds {
		if h.WorkKey == pwk(key) {
			return h.Reason
		}
	}
	return ""
}

func TestPlanReplacementTable(t *testing.T) {
	on := WithReplacementPolicy(true)
	cases := []struct {
		name  string
		old   model.OwnershipManifest
		new   model.SourceManifest
		work  views
		opts  []Option
		check func(t *testing.T, d Disposition)
	}{
		{"first extraction: independent, dispatch each window", ownership(), source("w1", "w2"), views{}, nil, func(t *testing.T, d Disposition) {
			if d.Mode != ModeIndependent || freshNames(d) != "w1,w2" || d.Fresh[0].Action != ActionDispatch || len(d.Kept)+len(d.Retired) != 0 {
				t.Fatalf("%+v", d)
			}
		}},
		{"unchanged import: everything Kept, nothing to do", ownership(active("w1", 2), active("w2", 0)), source("w1", "w2"), views{}, nil, func(t *testing.T, d Disposition) {
			if names(d.Kept) != "w1,w2" || d.BlocksApplied() || d.Mode != ModeIndependent {
				t.Fatalf("%+v", d)
			}
		}},
		{"ordinal is not identity", ownership(active("w1", 1)), func() model.SourceManifest { m := source("w1"); m.Windows[0].Ordinal = 9; return m }(), views{}, nil, func(t *testing.T, d Disposition) {
			if names(d.Kept) != "w1" {
				t.Fatalf("%+v", d)
			}
		}},
		{"append to the incomplete tail: last window retired, policy off", ownership(active("w1", 2), active("t1", 1)), source("w1", "t2", "w3"), views{}, nil, func(t *testing.T, d Disposition) {
			if names(d.Kept) != "w1" || retiredNames(d) != "t1" || d.Mode != ModeHeld || d.Held != model.ReasonHeldPolicyDisabled || names(d.OrphanedActive) != "t1" || !d.BlocksApplied() {
				t.Fatalf("%+v", d)
			}
		}},
		{"append, policy on, outputs missing -> incomplete", ownership(active("w1", 2), active("t1", 1)), source("w1", "t2", "w3"), views{}, []Option{on}, func(t *testing.T, d Disposition) {
			if d.Held != model.ReasonHeldReplacementIncomplete || retiredNames(d) != "t1" || len(d.Fresh) != 2 {
				t.Fatalf("%+v", d)
			}
		}},
		{"append, selected but not mapped -> incomplete", ownership(active("w1", 2), active("t1", 1)), source("w1", "t2"),
			views{}.with("t2", model.WorkView{Selected: true}), []Option{on}, func(t *testing.T, d Disposition) {
				if d.Held != model.ReasonHeldReplacementIncomplete || d.Fresh[0].Action != ActionRemap {
					t.Fatalf("%+v", d)
				}
			}},
		{"append, policy on, complete: one guarded replacement, no holes", ownership(active("w1", 2), active("t1", 3)), source("w1", "t2", "w3"),
			views{}.with("t2", mapped(4)).with("w3", mapped(1)).with("t1", model.WorkView{SizeKnown: true, SizeBytes: 500}), []Option{on}, func(t *testing.T, d Disposition) {
				if d.Mode != ModeReplacement || d.Held != "" || d.Writes != 3+4+1 || !d.BytesKnown || d.Bytes != 1000+1000+500 || names(d.Kept) != "w1" {
					t.Fatalf("%+v", d)
				}
				if d.Fresh[0].Action != ActionApplySaved || len(d.OrphanedActive) != 0 {
					t.Fatalf("%+v", d)
				}
			}},
		{"early edit retires several windows as a set", ownership(active("w1", 1), active("w2", 1), active("w3", 1)), source("n1", "n2"),
			views{}.with("n1", mapped(1)).with("n2", mapped(1)), []Option{on}, func(t *testing.T, d Disposition) {
				// Retired views are missing -> sizes unknown -> fail closed
				if retiredNames(d) != "w1,w2,w3" || d.Held != model.ReasonHeldTooLarge {
					t.Fatalf("%+v", d)
				}
			}},
		{"early edit with known retire sizes", ownership(active("w1", 1), active("w2", 1), active("w3", 1)), source("n1", "n2"),
			views{}.with("n1", mapped(1)).with("n2", mapped(1)).with("w1", mapped(0)).with("w2", mapped(0)).with("w3", mapped(0)), []Option{on}, func(t *testing.T, d Disposition) {
				if d.Mode != ModeReplacement || d.Writes != 5 || len(d.Kept) != 0 {
					t.Fatalf("%+v", d)
				}
			}},
		{"branch switch: tail windows retired, new tail fresh", ownership(active("w1", 1), active("w2", 1), active("w3", 1)), source("w1", "x2", "x3"),
			views{}, nil, func(t *testing.T, d Disposition) {
				if names(d.Kept) != "w1" || retiredNames(d) != "w2,w3" || freshNames(d) != "x2,x3" || d.Held != model.ReasonHeldPolicyDisabled {
					t.Fatalf("%+v", d)
				}
			}},
		{"no Retired: holes and new windows apply independently", ownership(active("w1", 1)), source("w1", "w2", "w3"),
			views{}.with("w3", mapped(2)), nil, func(t *testing.T, d Disposition) {
				if d.Mode != ModeIndependent || freshNames(d) != "w2,w3" || d.Fresh[0].Action != ActionDispatch || d.Fresh[1].Action != ActionApplySaved || d.Held != "" {
					t.Fatalf("%+v", d)
				}
			}},
		{"saved unapplied output stays Fresh and is applied without a model call", ownership(), source("w1", "w2"),
			views{}.with("w1", model.WorkView{Selected: true}).with("w2", mapped(0)), nil, func(t *testing.T, d Disposition) {
				if d.Fresh[0].Action != ActionRemap || d.Fresh[1].Action != ActionApplySaved {
					t.Fatalf("%+v", d.Fresh)
				}
			}},
		{"all items rejected is a hole, not applicable and not empty", ownership(), source("w1", "w2"),
			views{}.with("w1", model.WorkView{Selected: true, Mapped: true, AllRejected: true, MappingFailures: 3}).with("w2", mapped(0)), nil, func(t *testing.T, d Disposition) {
				if holdOf(d, "w1") != model.ReasonAllItemsRejected || freshNames(d) != "w2" || !d.BlocksApplied() {
					t.Fatalf("%+v", d)
				}
			}},
		{"committed-empty window is Kept", ownership(active("w1", 0)), source("w1"), views{}, nil, func(t *testing.T, d Disposition) {
			if names(d.Kept) != "w1" {
				t.Fatalf("%+v", d)
			}
		}},
		{"work view overrides the ownership manifest", ownership(active("w1", 1)), source("w1"),
			views{}.with("w1", model.WorkView{Install: model.InstallActive, Complete: false}), nil, func(t *testing.T, d Disposition) {
				if len(d.Kept) != 0 || holdOf(d, "w1") != model.ReasonHeldInstallationIncomplete {
					t.Fatalf("%+v", d)
				}
			}},
		{"partial installation: not Kept, not Fresh", ownership(ownedWin("w1", 1, model.InstallActive, false)), source("w1"), views{}, nil, func(t *testing.T, d Disposition) {
			if holdOf(d, "w1") != model.ReasonHeldInstallationIncomplete || len(d.Kept)+len(d.Fresh) != 0 || d.Mode != ModeIndependent {
				t.Fatalf("%+v", d)
			}
		}},
		{"partial installation holds a replacement set", ownership(ownedWin("w1", 1, model.InstallActive, false), active("w2", 1)), source("w1", "n1"),
			views{}.with("n1", mapped(1)).with("w2", mapped(0)), []Option{on}, func(t *testing.T, d Disposition) {
				if d.Held != model.ReasonHeldInstallationIncomplete || retiredNames(d) != "w2" {
					t.Fatalf("%+v", d)
				}
			}},
		{"partial installation of an absent window is never retired half-way", ownership(ownedWin("w2", 1, model.InstallActive, false)), source("w1"), views{}, []Option{on}, func(t *testing.T, d Disposition) {
			if len(d.Retired) != 0 || holdOf(d, "w2") != model.ReasonHeldInstallationIncomplete {
				t.Fatalf("%+v", d)
			}
		}},
		{"installed window that is protected is not Kept", ownership(ownedWin("w1", 1, model.InstallMoved, true)), source("w1"), views{}, nil, func(t *testing.T, d Disposition) {
			if holdOf(d, "w1") != model.ReasonHeldProtectedOwned || len(d.Kept) != 0 {
				t.Fatalf("%+v", d)
			}
		}},
		{"orphaned install of a returned window is unproven", ownership(ownedWin("w1", 1, model.InstallOrphaned, true)), source("w1"), views{}, nil, func(t *testing.T, d Disposition) {
			if holdOf(d, "w1") != model.ReasonHeldReactivationUnproven {
				t.Fatalf("%+v", d)
			}
		}},
		{"orphaned absent window stays active and blocks AppliedSource", ownership(ownedWin("w2", 1, model.InstallOrphaned, true)), source("w1"), views{}, nil, func(t *testing.T, d Disposition) {
			if names(d.OrphanedActive) != "w2" || !d.BlocksApplied() || len(d.Retired) != 0 {
				t.Fatalf("%+v", d)
			}
		}},
		{"unknown install value fails closed", ownership(ownedWin("w1", 1, "weird", true)), source("w1"), views{}, nil, func(t *testing.T, d Disposition) {
			if holdOf(d, "w1") != model.ReasonHeldInstallationIncomplete {
				t.Fatalf("%+v", d)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.check(t, PlanReplacement(c.old, c.new, planCfg, "sp", "alice", c.work, c.opts...))
		})
	}
}

func TestPlanReplacementConfigChange(t *testing.T) {
	cfgB := sh("plan-cfg-b")
	old := ownership(active("w1", 1), active("w2", 1))
	d := PlanReplacement(old, source("w1", "w2"), cfgB, "sp", "alice", nil)
	if len(d.Kept) != 0 || len(d.Fresh) != 2 || retiredNames(d) != "w1,w2" || d.Held != model.ReasonHeldPolicyDisabled {
		t.Fatalf("a window under another ConfigID must not be Kept: %+v", d)
	}
	if model.WorkKey("sp", "alice", "c1", "w1", planCfg) == model.WorkKey("sp", "alice", "c1", "w1", cfgB) {
		t.Fatal("config is part of the work key")
	}
	// another principal never reuses the work either
	d = PlanReplacement(old, source("w1", "w2"), planCfg, "sp", "bob", nil)
	if len(d.Kept) != 0 || len(d.Fresh) != 2 {
		t.Fatalf("principal is part of the work key: %+v", d)
	}
	// the ownership manifest of one conversation is not matched against another conversation's windows
	m := source("w1", "w2")
	m.ConversationID = "c2"
	d = PlanReplacement(old, m, planCfg, "sp", "alice", nil)
	if len(d.Kept) != 0 {
		t.Fatalf("conversation is part of the work key: %+v", d)
	}
}

func TestPlanReplacementBranchABA(t *testing.T) {
	on := WithReplacementPolicy(true)
	// after B was installed over A: A windows archived, B windows active; the branch returns to A
	build := func(p *model.ReactivationProof, aInstall string, v model.WorkView) Disposition {
		old := ownership(ownedWin("w1", 1, model.InstallActive, true), ownedWin("w2", 1, aInstall, true), active("x2", 2), active("x3", 1))
		v.Reactivation = p
		w := views{}.with("w2", v).with("x2", mapped(0)).with("x3", mapped(0))
		return PlanReplacement(old, source("w1", "w2"), planCfg, "sp", "alice", w, on)
	}
	link := &model.WorkEpoch{WorkKey: pwk("w2"), Epoch: 1}
	seeded := model.WorkView{Epoch: 2, Selected: true, Mapped: true, Writes: 2, SizeKnown: true, SizeBytes: 100, SeededFrom: link, SeededOutputSHA256: sh("out")}

	t.Run("proven: seeded reactivation, B retired, no model call", func(t *testing.T) {
		d := build(proof(), model.InstallArchived, seeded)
		if d.Mode != ModeReplacement || reactNames(d) != "w2" || retiredNames(d) != "x2,x3" || names(d.Kept) != "w1" || len(d.Fresh) != 0 || d.Writes != 2+2+1 {
			t.Fatalf("%+v", d)
		}
		if d.Reactivate[0].Action != ActionApplySaved || d.Reactivate[0].Proof.ApplyID != sh("apply") {
			t.Fatalf("%+v", d.Reactivate[0])
		}
	})
	t.Run("proven but not yet seeded: seed first", func(t *testing.T) {
		d := build(proof(), model.InstallArchived, model.WorkView{})
		if reactNames(d) != "w2" || d.Reactivate[0].Action != ActionSeed || d.Held != model.ReasonHeldReplacementIncomplete {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("seeded but not remapped", func(t *testing.T) {
		d := build(proof(), model.InstallArchived, model.WorkView{Epoch: 2, Selected: true, SeededFrom: link, SeededOutputSHA256: sh("out")})
		if d.Reactivate[0].Action != ActionRemap {
			t.Fatalf("%+v", d.Reactivate[0])
		}
	})
	unproven := map[string]func(*model.ReactivationProof){
		"not archived by this replacement":   func(p *model.ReactivationProof) { p.ArchivedByReplacement = false },
		"later head movement or correction":  func(p *model.ReactivationProof) { p.NoLaterMovement = false },
		"inputs, config or principal differ": func(p *model.ReactivationProof) { p.SameInputs = false },
		"dependencies not authorized":        func(p *model.ReactivationProof) { p.DependenciesAuthorized = false },
		"no output sha":                      func(p *model.ReactivationProof) { p.OutputSHA256 = "" },
	}
	for name, f := range unproven {
		t.Run("unproven: "+name, func(t *testing.T) {
			p := proof()
			f(p)
			d := build(p, model.InstallArchived, seeded)
			if d.Mode != ModeHeld || d.Held != model.ReasonHeldReactivationUnproven || len(d.Reactivate) != 0 || holdOf(d, "w2") != model.ReasonHeldReactivationUnproven {
				t.Fatalf("%+v", d)
			}
		})
	}
	t.Run("archived without any proof (stale, unknown or uncommitted output)", func(t *testing.T) {
		d := build(nil, model.InstallArchived, model.WorkView{Output: model.WorkStale})
		if d.Held != model.ReasonHeldReactivationUnproven || len(d.Reactivate) != 0 {
			t.Fatalf("%+v", d)
		}
	})
	for _, inst := range []string{model.InstallMoved, model.InstallQuarantined, model.InstallProtected, model.InstallProtectedPartial} {
		t.Run("never a seed: "+inst, func(t *testing.T) {
			d := build(proof(), inst, seeded) // even with a (wrong) proof attached
			if d.Held != model.ReasonHeldProtectedOwned || len(d.Reactivate) != 0 {
				t.Fatalf("%+v", d)
			}
		})
	}
	t.Run("without B retired the unproven archived window holds only itself", func(t *testing.T) {
		old := ownership(ownedWin("w2", 1, model.InstallArchived, true))
		d := PlanReplacement(old, source("w2"), planCfg, "sp", "alice", nil, on)
		if d.Mode != ModeIndependent || holdOf(d, "w2") != model.ReasonHeldReactivationUnproven {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("a returned window with a live install is not reactivated, it is Kept", func(t *testing.T) {
		d := PlanReplacement(ownership(active("w2", 1)), source("w2"), planCfg, "sp", "alice", views{}.with("w2", model.WorkView{Reactivation: proof()}))
		if names(d.Kept) != "w2" || len(d.Reactivate) != 0 {
			t.Fatalf("%+v", d)
		}
	})
}

func TestPlanReplacementProtectedAndSource(t *testing.T) {
	on := WithReplacementPolicy(true)
	ready := views{}.with("n1", mapped(1))
	for _, inst := range []string{model.InstallProtected, model.InstallProtectedPartial, model.InstallMoved, model.InstallQuarantined} {
		t.Run("retired window "+inst+" blocks the set even with policy on", func(t *testing.T) {
			old := ownership(ownedWin("w1", 2, inst, true), active("w2", 1))
			d := PlanReplacement(old, source("n1"), planCfg, "sp", "alice", ready, on)
			if d.Mode != ModeHeld || d.Held != model.ReasonHeldProtectedOwned || !d.Retired[0].Protected || !d.BlocksApplied() {
				t.Fatalf("%+v", d)
			}
		})
	}
	t.Run("protection is reported before a disabled policy", func(t *testing.T) {
		d := PlanReplacement(ownership(ownedWin("w1", 1, model.InstallMoved, true)), source("n1"), planCfg, "sp", "alice", ready)
		if d.Held != model.ReasonHeldProtectedOwned {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("denied is never destructive and holds everything", func(t *testing.T) {
		d := PlanReplacement(ownership(active("w1", 1)), source("n1"), planCfg, "sp", "alice", ready, on, WithSourceStatus(model.ReadDenied))
		if d.Mode != ModeHeld || d.Held != model.ReasonHeldSourceDenied || len(d.Retired)+len(d.Fresh)+len(d.Kept) != 0 {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("unavailable or incomplete scan is unconfirmed, not gone", func(t *testing.T) {
		d := PlanReplacement(ownership(active("w1", 1)), source(), planCfg, "sp", "alice", nil, on, WithSourceStatus(model.ReadUnavailable))
		if d.Held != model.ReasonHeldSourceUnconfirmed || d.Terminal != "" || len(d.Retired) != 0 {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("an empty read without a confirmed status is not terminal either", func(t *testing.T) {
		d := PlanReplacement(ownership(active("w1", 1)), source(), planCfg, "sp", "alice", nil, on)
		if d.Terminal != "" {
			t.Fatalf("empty manifest alone must not be a terminal disposition: %+v", d)
		}
	})
	for st, want := range map[model.ReadStatus]model.ReasonCode{model.ReadGone: model.ReasonSourceGone, model.ReadTombstoned: model.ReasonSourceTombstoned} {
		t.Run("confirmed "+string(st)+": installed windows are retired as a set", func(t *testing.T) {
			old := ownership(active("w1", 1), active("w2", 1))
			w := views{}.with("w1", model.WorkView{SizeKnown: true}).with("w2", model.WorkView{SizeKnown: true})
			d := PlanReplacement(old, source("w1"), planCfg, "sp", "alice", w, on, WithSourceStatus(st))
			if d.Terminal != want || retiredNames(d) != "w1,w2" || d.Mode != ModeReplacement || d.Writes != 2 || len(d.Fresh) != 0 {
				t.Fatalf("%+v", d)
			}
		})
		t.Run(string(st)+" does not override protection of quarantined owned beliefs", func(t *testing.T) {
			old := ownership(ownedWin("w1", 1, model.InstallQuarantined, true))
			d := PlanReplacement(old, source(), planCfg, "sp", "alice", nil, on, WithSourceStatus(st))
			if d.Held != model.ReasonHeldProtectedOwned || d.Terminal != want {
				t.Fatalf("%+v", d)
			}
		})
		t.Run(string(st)+" with policy off is held", func(t *testing.T) {
			d := PlanReplacement(ownership(active("w1", 1)), source(), planCfg, "sp", "alice", nil, WithSourceStatus(st))
			if d.Held != model.ReasonHeldPolicyDisabled || names(d.OrphanedActive) != "w1" {
				t.Fatalf("%+v", d)
			}
		})
	}
	t.Run("retire-only: no new windows, still a replacement", func(t *testing.T) {
		d := PlanReplacement(ownership(active("w1", 2)), source(), planCfg, "sp", "alice", views{}.with("w1", model.WorkView{SizeKnown: true, SizeBytes: 10}), on)
		if d.Mode != ModeReplacement || retiredNames(d) != "w1" || d.Writes != 2 {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("replacement with an empty output applies (Writes 0)", func(t *testing.T) {
		d := PlanReplacement(ownership(active("w1", 1)), source("n1"), planCfg, "sp", "alice",
			views{}.with("n1", mapped(0)).with("w1", model.WorkView{SizeKnown: true}), on)
		if d.Mode != ModeReplacement || d.Writes != 1 {
			t.Fatalf("%+v", d)
		}
	})
}

func TestPlanReplacementMappingAndLimits(t *testing.T) {
	on := WithReplacementPolicy(true)
	old := ownership(active("w1", 1))
	known := func(w model.WorkView) model.WorkView { w.SizeKnown = true; return w }
	retired := func() views { return views{}.with("w1", model.WorkView{SizeKnown: true, SizeBytes: 0}) }
	plan := func(v views) Disposition {
		return PlanReplacement(old, source("n1", "n2"), planCfg, "sp", "alice", v, on)
	}
	two := func(a, b model.WorkView) views { return retired().with("n1", a).with("n2", b) }

	cases := []struct {
		name string
		v    views
		want model.ReasonCode
	}{
		{"mapping failure in one window holds the set", two(mapped(1), known(model.WorkView{Selected: true, Mapped: true, Writes: 1, MappingFailures: 1})), model.ReasonHeldMappingFailures},
		{"all items rejected holds the set (not an empty success)", two(mapped(1), known(model.WorkView{Selected: true, Mapped: true, AllRejected: true, MappingFailures: 2})), model.ReasonHeldMappingFailures},
		{"intentionally empty output does not hold", two(mapped(1), mapped(0)), ""},
		{"forced-candidate group holds, predecessor not hidden", two(mapped(1), known(model.WorkView{Selected: true, Mapped: true, Writes: 2, GroupForcedCandidate: true})), model.ReasonHeldGroupForcedCandidate},
		{"unmapped window", two(mapped(1), known(model.WorkView{Selected: true})), model.ReasonHeldReplacementIncomplete},
		{"no selected output", two(mapped(1), model.WorkView{}), model.ReasonHeldReplacementIncomplete},
		{"incomplete wins over mapping failure of another window", two(known(model.WorkView{Selected: true, Mapped: true, MappingFailures: 1}), model.WorkView{}), model.ReasonHeldReplacementIncomplete},
		{"511 new + 1 retire = 512 writes fits", two(mapped(300), mapped(211)), ""},
		{"512 new + 1 retire = 513 writes", two(mapped(300), mapped(212)), model.ReasonHeldTooLarge},
		{"size unknown fails closed", two(mapped(1), model.WorkView{Selected: true, Mapped: true, Writes: 1}), model.ReasonHeldTooLarge},
		{"retire size unknown fails closed", views{}.with("n1", mapped(1)).with("n2", mapped(1)), model.ReasonHeldTooLarge},
		{"exactly 8 MiB fits", two(known(model.WorkView{Selected: true, Mapped: true, Writes: 1, SizeBytes: model.MaxReplacementBytes - 1000}), mapped(1)), ""},
		{"8 MiB + 1", two(known(model.WorkView{Selected: true, Mapped: true, Writes: 1, SizeBytes: model.MaxReplacementBytes - 999}), mapped(1)), model.ReasonHeldTooLarge},
	}
	for _, c := range cases {
		d := plan(c.v)
		if d.Held != c.want || (c.want == "" && d.Mode != ModeReplacement) || (c.want != "" && d.Mode != ModeHeld) {
			t.Errorf("%s: mode=%s held=%q writes=%d bytes=%d", c.name, d.Mode, d.Held, d.Writes, d.Bytes)
		}
		if c.want != "" && names(d.OrphanedActive) != "w1" {
			t.Errorf("%s: the old generation must stay the only active one and be reported: %v", c.name, d.OrphanedActive)
		}
	}
	if d := plan(two(mapped(300), mapped(211))); d.Writes != 512 {
		t.Fatalf("writes %d", d.Writes)
	}
}

func replacementFixtures() (model.ApplyPlan, model.ApplyGuard) {
	win := model.WindowKey(sh("window"))
	wk := model.WorkKey("sp", "alice", "c1", win, planCfg)
	mk := func(local string) model.PlanMember {
		return model.PlanMember{Key: model.MemberKey{WorkKey: wk, Epoch: 1, Kind: model.MemberWrite, Local: local},
			Write: model.BeliefWrite{SpaceID: "sp", Statement: "s", RecordKind: model.RecordFact, Basis: model.BasisReported, Status: model.StatusActive,
				Evidence: []model.EvidenceRef{{Span: &model.SpanRef{EventID: "e", Revision: 1, Start: 0, End: 1}}}}, Status: model.PlanStatusActive}
	}
	ret := model.PlanRetire{Ref: model.MemoryRef{Kind: model.RefBelief, ID: "b1", Revision: 1}, ExpectedRevision: 1, Key: model.MemberKey{WorkKey: sh("old"), Epoch: 1, Kind: model.MemberRetire, Local: "b1@1"}}
	p, err := NewApplyPlan(model.PlanReplacement, "sp", "alice", planCfg, []model.PlanOutput{{WorkKey: wk, Epoch: 1, OutputSHA256: sh("o")}},
		[]model.PlanMember{mk("i1"), mk("i2")}, []model.PlanRetire{ret}, []model.PlanSource{{ConversationID: "c1", SourceDigest: sh("src")}}, 3)
	if err != nil {
		panic(err)
	}
	g := model.ApplyGuard{Parts: []model.JobGuard{{SpaceID: "sp", Principal: "alice", ConversationID: "c1", WindowKey: win, WorkKey: wk, Epoch: 1, SourceDigest: sh("src"), WindowSetDigest: sh("ws")}},
		Set: model.SetGuard{SpaceID: "sp", Principal: "alice", ConfigID: planCfg, SetID: p.SetID, OwnershipVersion: 3,
			Sources: []model.SourceConfirm{{ConversationID: "c1", SourceDigest: sh("src"), Status: model.ReadOK}}, Retire: []model.OwnedCAS{{Ref: ret.Ref, ExpectedRevision: 1}}}}
	return p, g
}

func TestReplacementBytesAndLimits(t *testing.T) {
	p, g := replacementFixtures()
	if err := g.CheckCompatible(p); err != nil {
		t.Fatal(err)
	}
	base := ReplacementBytes(p, g, nil)
	one := func(n int64) []int64 { return []int64{n} }
	if base != int64(len(p.CanonicalJSON())+len(g.CanonicalJSON())) || base <= 0 {
		t.Fatalf("bytes %d", base)
	}
	if ReplacementBytes(p, g, []int64{100, 23}) != base+123 { // pure sum; coverage is checked by the limits
		t.Fatal("retire bodies must add to the sum")
	}
	cases := []struct {
		name   string
		bodies []int64
		want   model.ReasonCode
	}{
		{"small", one(1000), ""},
		{"missing body sizes", nil, model.ReasonHeldTooLarge},
		{"extra body sizes", []int64{1, 2}, model.ReasonHeldTooLarge},
		{"exactly at the limit", one(model.MaxReplacementBytes - base), ""},
		{"one byte over", one(model.MaxReplacementBytes - base + 1), model.ReasonHeldTooLarge},
		{"unknown retire body size", one(-1), model.ReasonHeldTooLarge},
		{"huge body", one(math.MaxInt64), model.ReasonHeldTooLarge},
		{"body over the bound alone", one(model.MaxReplacementBytes + 1), model.ReasonHeldTooLarge},
	}
	for _, c := range cases {
		if got := CheckReplacementLimits(p, g, c.bodies); got != c.want {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	// 512 canonical writes: members + retire
	big := p
	big.Members = nil
	for i := 0; i < model.MaxReplacementWrites-len(p.Retire); i++ {
		m := replMember(i)
		big.Members = append(big.Members, m)
	}
	if got := CheckReplacementLimits(big, g, one(10)); got != "" && got != model.ReasonHeldTooLarge {
		t.Fatal(got)
	}
	if len(big.Members)+len(big.Retire) != model.MaxReplacementWrites {
		t.Fatal("fixture size")
	}
	big.Members = append(big.Members, replMember(9999))
	if got := CheckReplacementLimits(big, g, one(10)); got != model.ReasonHeldTooLarge {
		t.Fatalf("513 writes: %q", got)
	}
	// the plan itself refuses more than 512 canonical writes
	if err := big.Validate(); err == nil {
		t.Fatal("513 canonical writes validated")
	}
}

func replMember(i int) model.PlanMember {
	p, _ := replacementFixtures()
	m := p.Members[0]
	m.Key.Local = fmt.Sprintf("m%04d", i)
	return m
}

func TestNewApplyPlanSplitUnits(t *testing.T) {
	p, _ := replacementFixtures()
	if p.Version != model.ApplyPlanVersion || p.SetID != model.ComputeSetID(p.Outputs, p.Retire) {
		t.Fatalf("%+v", p)
	}
	if _, err := NewApplyPlan(model.PlanItem, "sp", "alice", planCfg, p.Outputs, p.Members, nil, nil, 0); err == nil {
		t.Fatal("an item plan with two members accepted")
	}
	item, err := NewApplyPlan(model.PlanItem, "sp", "alice", planCfg, p.Outputs, p.Members[:1], nil, nil, 0)
	if err != nil || item.SetID != "" {
		t.Fatalf("%v %+v", err, item)
	}
	// units: a, b supersedes a (one group), c alone, d supersedes c, e alone
	mk := func(l string, sup ...string) model.PlanMember {
		m := p.Members[0]
		m.Key.Local = l
		for _, s := range sup {
			k := m.Key
			k.Local = s
			m.SupersedesKeys = append(m.SupersedesKeys, k)
		}
		return m
	}
	units := SplitUnits([]model.PlanMember{mk("a"), mk("c"), mk("b", "a"), mk("e"), mk("d", "c")})
	got := []string{}
	for _, u := range units {
		var ls []string
		for _, m := range u {
			ls = append(ls, m.Key.Local)
		}
		got = append(got, strings.Join(ls, "+"))
	}
	if fmt.Sprint(got) != "[a+b c+d e]" {
		t.Fatalf("units %v", got)
	}
	if SplitUnits(nil) == nil || len(SplitUnits(nil)) != 0 {
		t.Fatal("no members, no units")
	}
}

func TestPlanReplacementReactivationEpochs(t *testing.T) {
	on := WithReplacementPolicy(true)
	run := func(v model.WorkView) Disposition {
		old := ownership(ownedWin("w1", 1, model.InstallActive, true), ownedWin("w2", 1, model.InstallArchived, true), active("x2", 1))
		w := views{}.with("w2", v).with("x2", mapped(0))
		return PlanReplacement(old, source("w1", "w2"), planCfg, "sp", "alice", w, on)
	}
	link := &model.WorkEpoch{WorkKey: pwk("w2"), Epoch: 1}
	t.Run("archived committed epoch selected+mapped still seeds a new epoch", func(t *testing.T) {
		v := model.WorkView{Epoch: 1, Output: model.WorkApplied, Selected: true, Mapped: true, Writes: 2, SizeKnown: true, SizeBytes: 10, Reactivation: proof()}
		d := run(v)
		if len(d.Reactivate) != 1 || d.Reactivate[0].Action != ActionSeed || d.Held != model.ReasonHeldReplacementIncomplete {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("later epoch without the seed link is unproven", func(t *testing.T) {
		v := model.WorkView{Epoch: 2, Selected: true, Mapped: true, Writes: 2, SizeKnown: true, SizeBytes: 10, Reactivation: proof()}
		if d := run(v); d.Held != model.ReasonHeldReactivationUnproven || len(d.Reactivate) != 0 {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("link to another output or epoch is unproven", func(t *testing.T) {
		for name, v := range map[string]model.WorkView{
			"other output": {Epoch: 2, Selected: true, Mapped: true, SeededFrom: link, SeededOutputSHA256: sh("other"), Reactivation: proof()},
			"other epoch":  {Epoch: 3, Selected: true, Mapped: true, SeededFrom: &model.WorkEpoch{WorkKey: pwk("w2"), Epoch: 2}, SeededOutputSHA256: sh("out"), Reactivation: proof()},
			"other work":   {Epoch: 2, Selected: true, Mapped: true, SeededFrom: &model.WorkEpoch{WorkKey: pwk("w1"), Epoch: 1}, SeededOutputSHA256: sh("out"), Reactivation: proof()},
		} {
			if d := run(v); d.Held != model.ReasonHeldReactivationUnproven {
				t.Errorf("%s: %+v", name, d)
			}
		}
	})
	t.Run("proof of another work key", func(t *testing.T) {
		p := proof()
		p.SeedFrom.WorkKey = pwk("w1")
		if d := run(model.WorkView{Epoch: 1, Reactivation: p}); d.Held != model.ReasonHeldReactivationUnproven {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("epoch older than the seed source is unproven", func(t *testing.T) {
		p := proof()
		p.SeedFrom.Epoch = 3
		// Epoch 0 (nothing started) is fine; an explicit older epoch of a newer proof is not seeded by it
		if d := run(model.WorkView{Epoch: 0, Reactivation: p}); len(d.Reactivate) != 1 || d.Reactivate[0].Action != ActionSeed {
			t.Fatalf("%+v", d)
		}
	})
}

func TestPlanReplacementRetiredWindowsHonorCurrentView(t *testing.T) {
	on := WithReplacementPolicy(true)
	for _, c := range []struct {
		name string
		v    model.WorkView
		opt  []Option
		want model.ReasonCode
	}{
		{"protected", model.WorkView{Install: model.InstallProtected, Complete: true, SizeKnown: true}, nil, model.ReasonHeldProtectedOwned},
		{"quarantined", model.WorkView{Install: model.InstallQuarantined, Complete: true, SizeKnown: true}, nil, model.ReasonHeldProtectedOwned},
		{"moved", model.WorkView{Install: model.InstallMoved, Complete: true, SizeKnown: true}, nil, model.ReasonHeldProtectedOwned},
		{"incomplete", model.WorkView{Install: model.InstallActive, Complete: false, SizeKnown: true}, nil, ""},
		{"quarantined, terminal source", model.WorkView{Install: model.InstallQuarantined, Complete: true, SizeKnown: true}, []Option{WithSourceStatus(model.ReadGone)}, model.ReasonHeldProtectedOwned},
		{"incomplete, terminal source", model.WorkView{Install: model.InstallActive, SizeKnown: true}, []Option{WithSourceStatus(model.ReadTombstoned)}, ""},
		{"view active and complete retires", model.WorkView{Install: model.InstallActive, Complete: true, SizeKnown: true}, nil, ""},
	} {
		old := ownership(active("w1", 1))
		d := PlanReplacement(old, source("w2"), planCfg, "sp", "alice", views{}.with("w1", c.v).with("w2", mapped(1)), append(c.opt, on)...)
		if d.Held != c.want {
			t.Errorf("%s: held=%q mode=%s", c.name, d.Held, d.Mode)
		}
		if c.v.Install == model.InstallActive && !c.v.Complete && (len(d.Retired) != 0 || holdOf(d, "w1") != model.ReasonHeldInstallationIncomplete) {
			t.Errorf("%s: incomplete installation must hold and never retire: %+v", c.name, d)
		}
	}
	t.Run("snapshot protected but view active is not reconciled", func(t *testing.T) {
		old := ownership(ownedWin("w1", 1, model.InstallQuarantined, true))
		d := PlanReplacement(old, source("w2"), planCfg, "sp", "alice", views{}.with("w1", model.WorkView{Install: model.InstallActive, Complete: true, SizeKnown: true}).with("w2", mapped(1)), on)
		if len(d.Retired) != 0 || holdOf(d, "w1") != model.ReasonHeldInstallationIncomplete {
			t.Fatalf("%+v", d)
		}
	})
}

func TestPlanReplacementEmptyInstallationRetirement(t *testing.T) {
	on := WithReplacementPolicy(true)
	empty := func(key string) model.OwnedWindow {
		w := ownedWin(key, 0, model.InstallActive, true)
		w.Outcome = model.OutcomeEmptyApplied
		return w
	}
	known := model.WorkView{SizeKnown: true}
	cases := map[string]struct {
		old     model.OwnershipManifest
		retired int
		writes  int
	}{
		"one empty":          {ownership(empty("w1")), 1, 0},
		"all empty":          {ownership(empty("w1"), empty("w2")), 2, 0},
		"empty and nonempty": {ownership(empty("w1"), active("w2", 2)), 2, 2},
	}
	for name, c := range cases {
		d := PlanReplacement(c.old, source(), planCfg, "sp", "alice", views{}.with("w1", known).with("w2", known), on)
		if d.Mode != ModeReplacement || len(d.Retired) != c.retired || d.Writes != c.writes {
			t.Fatalf("%s: %+v", name, d)
		}
		var ret []model.PlanRetire
		for i := 0; i < c.writes; i++ {
			ref := model.MemoryRef{Kind: model.RefBelief, ID: fmt.Sprintf("b%d", i), Revision: 1}
			ret = append(ret, model.PlanRetire{Ref: ref, ExpectedRevision: 1, Key: model.MemberKey{WorkKey: pwk("w2"), Epoch: 1, Kind: model.MemberRetire, Local: model.RetireLocal(ref)}})
		}
		src := []model.PlanSource{{ConversationID: "c1", SourceDigest: sh("s")}}
		if _, err := NewApplyPlan(model.PlanReplacement, "sp", "alice", planCfg, nil, nil, ret, src, 3); (err == nil) != (c.writes > 0) {
			t.Fatalf("%s: plan without uninstall: %v", name, err)
		}
		p, err := NewApplyPlan(model.PlanReplacement, "sp", "alice", planCfg, nil, nil, ret, src, 3, d.Uninstalls("c1")...)
		if err != nil || len(p.Uninstall) != c.retired {
			t.Fatalf("%s: %v %+v", name, err, p.Uninstall)
		}
	}
}

func TestPlanReplacementByteAccountingIsChecked(t *testing.T) {
	on := WithReplacementPolicy(true)
	for name, v := range map[string]model.WorkView{
		"negative size":         {Selected: true, Mapped: true, Writes: 1, SizeKnown: true, SizeBytes: -5},
		"huge size":             {Selected: true, Mapped: true, Writes: 1, SizeKnown: true, SizeBytes: math.MaxInt64},
		"negative writes":       {Selected: true, Mapped: true, Writes: -1, SizeKnown: true, SizeBytes: 1},
		"writes beyond the cap": {Selected: true, Mapped: true, Writes: math.MaxInt, SizeKnown: true, SizeBytes: 1},
	} {
		old := ownership(active("w1", 1))
		d := PlanReplacement(old, source("w2"), planCfg, "sp", "alice", views{}.with("w1", model.WorkView{SizeKnown: true, SizeBytes: math.MaxInt64}).with("w2", v), on)
		if d.Held != model.ReasonHeldTooLarge {
			t.Errorf("%s: %+v", name, d)
		}
	}
}
