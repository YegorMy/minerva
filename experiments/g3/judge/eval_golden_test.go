package judge_test

import (
	"encoding/json"
	"sort"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
)

// Golden pins taken on the unchanged code before the eval slice (reader union, O2 policy v2,
// eval judge scope). They must stay green through the whole slice: legacy plans, samples,
// calibrations and the cal judge scope are byte-identical.

const (
	goldO2PolicyV1  = "211eac376403dbf9b908bb990d3d0e86100df3e23f1ed1b80300b6e14c914981"
	goldO2SampleV1  = "234ec84192b0d42380eb497d28b586d141b376d44e0cc852e06f81e85ce5b007"
	goldO2PlanV1    = "f43682ce0fc6b8eae6584d51e70c39d5a50fc2befe1f092c2c65141cd740b5e3"
	goldO2ManifV1   = "e77edf9901cdacb14d52dbcc2762e5c9c8ef512098bd2789a0a032b249c0ebd4"
	goldCalJSONV1   = "4a9a497b1f430ce2567d869ff7bad5370a09f157717fe73ab2053c3489f09eab"
	goldCalAllocID  = "a47345f7cd029a4043ca351ffd6bf44ab33f407053cd877ea2a2e0046fd8f659"
	goldCalPlanFull = "b7affe2a1b0d19ebe141c441bdb4249c6c52f8824365ba110437fe8a524a090c"
	goldCalPlanPart = "107372270f8f05b6fbc6739f2bb2c500fe7e74f2e593f035c9a40941b1d50cfc"
)

func TestEvalGoldenV1O2SampleAndPlanBytes(t *testing.T) {
	w := newWorld(t, 6)
	p, _ := w.build(t)
	s, err := judge.SelectO2(p, w.meta(p), judge.O2Policy{N: 15}, key)
	if err != nil {
		t.Fatal(err)
	}
	mb, _ := json.Marshal(s.O2)
	for name, p := range map[string][2]string{
		"policy sha": {string(s.O2.PolicySHA), goldO2PolicyV1}, "sample id": {string(s.O2.SampleID), goldO2SampleV1},
		"judge plan id": {string(s.JudgePlanID), goldO2PlanV1}, "manifest json": {string(ident.HashBytes(mb)), goldO2ManifV1},
	} {
		if p[0] != p[1] {
			t.Errorf("%s changed: %s", name, p[0])
		}
	}
}

func TestEvalGoldenV1CalibrationJSON(t *testing.T) {
	c := newCal(t)
	ls := c.owner(30, "yes")
	for i := 0; i < 3; i++ {
		ls[i].Label = "no"
	}
	c.in.Owner = ls
	cal, err := judge.Calibrate(c.in)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(cal)
	if got := ident.HashBytes(b); string(got) != goldCalJSONV1 {
		t.Errorf("v1 Calibration JSON changed: %s", got)
	}
}

// the cal judge scope: 705 calls, the same allocation, for a full and for a partly accepted plan
func TestEvalGoldenCalJudgeScopeIsStillSevenHundredFive(t *testing.T) {
	for name, partial := range map[string]bool{"full": false, "partial": true} {
		w := newWorld(t, 6)
		if partial {
			var ks []string
			for k := range w.sel {
				ks = append(ks, k)
			}
			sort.Strings(ks)
			for i, k := range ks {
				if i%3 == 0 {
					delete(w.sel, k)
				}
			}
		}
		plan, ps := w.build(t)
		dir := t.TempDir()
		if err := judge.Register(dir, newFakeJudge(), plan, ps, w.sel, opts(t)); err != nil {
			t.Fatal(err)
		}
		d, _ := rundb.OpenReadOnly(dir)
		r, err := d.Run(judge.BudgetScope)
		d.Close()
		wantPlan := goldCalPlanFull
		if partial {
			wantPlan = goldCalPlanPart
		}
		if err != nil || r.CallsCap != 705 || r.AllocationID != goldCalAllocID || string(plan.JudgePlanID) != wantPlan {
			t.Errorf("%s: cap %d alloc %s plan %s (%v)", name, r.CallsCap, r.AllocationID, plan.JudgePlanID, err)
		}
	}
}
