package model

// RFC-014 P2.3a phase A (model part).
//
// vector                                                   -> test
//
//	D3 SplitUnits lives in model (storage may not import extraction)   TestA03a_SplitUnitsInModel
//	D3 layout: items, groups, empty unit, all_rejected invalid          TestA03a_LayoutMembers

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func layoutMember(we WorkEpoch, local string, sup ...string) PlanMember {
	m := PlanMember{Key: MemberKey{we.WorkKey, we.Epoch, MemberWrite, local}, Status: PlanStatusActive,
		Write: BeliefWrite{SpaceID: "sp", Statement: "s " + local, RecordKind: RecordFact, Basis: BasisReported, Status: StatusActive}}
	for _, s := range sup {
		m.SupersedesKeys = append(m.SupersedesKeys, MemberKey{we.WorkKey, we.Epoch, MemberWrite, s})
	}
	return m
}

func unitsString(us [][]PlanMember) string {
	var out []string
	for _, u := range us {
		var ls []string
		for _, m := range u {
			ls = append(ls, m.Key.Local)
		}
		out = append(out, strings.Join(ls, "+"))
	}
	return fmt.Sprint(out)
}

func TestA03a_SplitUnitsInModel(t *testing.T) {
	we := WorkEpoch{strings.Repeat("a", 64), 1}
	got := SplitUnits([]PlanMember{layoutMember(we, "a"), layoutMember(we, "c"), layoutMember(we, "b", "a"), layoutMember(we, "e"), layoutMember(we, "d", "c")})
	if unitsString(got) != "[a+b c+d e]" {
		t.Fatalf("units %s", unitsString(got))
	}
	if g := SplitUnits(nil); g == nil || len(g) != 0 {
		t.Fatal("no members, no units (non-nil empty result)")
	}
}

func TestA03a_LayoutMembers(t *testing.T) {
	we := WorkEpoch{strings.Repeat("b", 64), 2}
	sha := strings.Repeat("c", 64)
	ms := []PlanMember{layoutMember(we, "a"), layoutMember(we, "b", "a"), layoutMember(we, "c")}
	us, err := LayoutMembers(we, sha, "mapped", ms)
	if err != nil || len(us) != 2 || us[0].Ix != 0 || us[1].Ix != 1 || len(us[0].Members) != 2 || len(us[1].Members) != 1 {
		t.Fatalf("mapped layout %+v %v", us, err)
	}
	if us[0].UnitID == "" || us[0].UnitID == us[1].UnitID || !isHex64(us[0].UnitID) {
		t.Fatalf("unit ids %q %q", us[0].UnitID, us[1].UnitID)
	}
	again, _ := LayoutMembers(we, sha, "mapped", ms)
	if fmt.Sprint(again) != fmt.Sprint(us) {
		t.Fatal("layout is not deterministic")
	}
	other, _ := LayoutMembers(we, strings.Repeat("d", 64), "mapped", ms)
	if other[0].UnitID == us[0].UnitID {
		t.Fatal("a unit id must depend on the selected output")
	}
	em, err := LayoutMembers(we, sha, "empty", nil)
	if err != nil || len(em) != 1 || em[0].Ix != 0 || len(em[0].Members) != 0 || em[0].UnitID == "" {
		t.Fatalf("empty layout %+v %v", em, err)
	}
	for name, c := range map[string]struct {
		outcome string
		ms      []PlanMember
	}{
		"all_rejected":              {"all_rejected", nil},
		"all_rejected with members": {"all_rejected", ms},
		"empty with members":        {"empty", ms},
		"mapped without members":    {"mapped", nil},
		"unknown outcome":           {"weird", ms},
	} {
		if _, err := LayoutMembers(we, sha, c.outcome, c.ms); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	foreign := layoutMember(WorkEpoch{strings.Repeat("e", 64), 1}, "x")
	if _, err := LayoutMembers(we, sha, "mapped", []PlanMember{foreign}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a member of another work epoch must be invalid, got %v", err)
	}
}

// D3 layout from a decoded mapping body (phase B).
func TestA03a_LayoutUnitsFromMappingBody(t *testing.T) {
	we := WorkEpoch{strings.Repeat("b", 64), 1}
	sha := strings.Repeat("c", 64)
	mk := func(outcome string, ms ...PlanMember) MappingBody {
		b := MappingBody{Version: MappingBodyVersion, Outcome: outcome}
		for _, m := range ms {
			b.Members = append(b.Members, MappingMember{Member: m})
			b.Dispositions = append(b.Dispositions, MappingDisposition{LocalID: m.Key.Local})
		}
		if outcome == MappingAllRejected {
			b.Dispositions = []MappingDisposition{{LocalID: "r", Rejected: true, Reason: ReasonQuoteNotFound}}
		}
		return b
	}
	ms := []PlanMember{layoutMember(we, "a"), layoutMember(we, "b", "a"), layoutMember(we, "c")}
	us, err := LayoutUnits(we, sha, mk(MappingMapped, ms...))
	want, _ := LayoutMembers(we, sha, MappingMapped, ms)
	if err != nil || len(us) != 2 || fmt.Sprint(us) != fmt.Sprint(want) {
		t.Fatalf("mapped %+v %v", us, err)
	}
	em, err := LayoutUnits(we, sha, mk(MappingEmpty))
	if err != nil || len(em) != 1 || len(em[0].Members) != 0 {
		t.Fatalf("empty %+v %v", em, err)
	}
	if _, err := LayoutUnits(we, sha, mk(MappingAllRejected)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("all_rejected must be ErrInvalid, got %v", err)
	}
	bad := mk(MappingMapped, ms...)
	bad.Outcome = MappingEmpty // inconsistent body
	if _, err := LayoutUnits(we, sha, bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an inconsistent body must be ErrInvalid, got %v", err)
	}
}
