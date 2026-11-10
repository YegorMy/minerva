package judge_test

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/judge"
)

// O2 policy v2 (E03, R1, R4): per-cell quotas, structural core, task-unique, metadata only.

var fiveCells = []string{"hybrid-luna", "hybrid-terra", "memory-luna", "memory-terra", "raw"}

func v2Policy() judge.O2Policy {
	return judge.O2Policy{Version: 2, Cells: fiveCells, PerCell: 8, Core: 6}
}

// o2World: nq questions in each of the five cells, the first `abst` questions abstained in every cell.
func o2World(t *testing.T, nq, abst int) *world {
	t.Helper()
	w := newWorld(t, nq)
	for tid, s := range w.sel {
		q := tid[strings.LastIndex(tid, "/")+1:]
		var n int
		fmt.Sscanf(q, "q%d", &n)
		out := answer.Output{Answer: "ответ " + tid, Citations: []string{"c001"}}
		if n <= abst {
			out = answer.Output{Abstained: true, Citations: []string{}}
		}
		s.Output, s.AnswerSHA = out, out.AnswerSHA()
		w.sel[tid] = s
	}
	return w
}

func selectV2(t *testing.T, w *world, pol judge.O2Policy) (judge.JudgePlan, map[string]judge.StratumMeta) {
	t.Helper()
	p, _ := w.build(t)
	meta := w.meta(p)
	for k, m := range meta {
		m.Empty = false
		meta[k] = m
	}
	s, err := judge.SelectO2(p, meta, pol, key)
	if err != nil {
		t.Fatal(err)
	}
	return s, meta
}

func tasksOf(p judge.JudgePlan) []string {
	var out []string
	for _, e := range p.O2.Selected {
		out = append(out, e.AnswerTaskID)
	}
	sort.Strings(out)
	return out
}

func quota(p judge.JudgePlan, cell string) judge.O2CellQuota {
	for _, q := range p.O2.Cells {
		if q.Cell == cell {
			return q
		}
	}
	return judge.O2CellQuota{Cell: "missing"}
}

func TestO2V2GivesEveryCellItsQuotaAndRecordsTheAccount(t *testing.T) {
	w := o2World(t, 12, 2)
	p, _ := selectV2(t, w, v2Policy())
	m := p.O2
	if m.PolicyVersion != 2 || m.PerCell != 8 || m.CoreTarget != 30 || m.Requested != 40 || len(m.Selected) != 40 || len(m.Cells) != 5 || m.Available != 60 {
		t.Fatalf("manifest %+v", m)
	}
	perCell := map[string]int{}
	seen := map[string]bool{}
	link := map[string]judge.PacketLink{}
	for _, l := range p.Links {
		link[l.BlindID] = l
	}
	for i, e := range m.Selected {
		if seen[e.AnswerTaskID] || (i > 0 && m.Selected[i-1].BlindID >= e.BlindID) {
			t.Fatalf("duplicate task or unsorted entry %s", e.BlindID)
		}
		seen[e.AnswerTaskID] = true
		perCell[link[e.BlindID].Cell]++
	}
	for _, c := range fiveCells {
		q := quota(p, c)
		if perCell[c] != 8 || q.Requested != 8 || q.CoreRequested != 6 || q.Selected != 8 || q.Shortage != 0 || q.SelectedCore < 6 || q.EligibleCore != 10 || q.Eligible != 12 {
			t.Errorf("%s: %d picked, %+v", c, perCell[c], q)
		}
	}
	// the three-cell variant of the plan is the same code: 10 per cell, 8 core
	p3, _ := selectV2(t, w, judge.O2Policy{Version: 2, Cells: fiveCells[:3], PerCell: 10, Core: 8})
	if len(p3.O2.Selected) != 30 || p3.O2.CoreTarget != 24 {
		t.Fatalf("three cells: %d selected, core target %d", len(p3.O2.Selected), p3.O2.CoreTarget)
	}
}

func TestO2V2CoreCountsTheFinalSampleIncludingStageBAndReportsTheShortfall(t *testing.T) {
	// nothing abstained: stage A fills 6 and stage B adds 2 more qualifying packets => final core 8
	p, _ := selectV2(t, o2World(t, 12, 0), v2Policy())
	for _, c := range fiveCells {
		if q := quota(p, c); q.SelectedCore != 8 || q.CoreShortfall() != 0 {
			t.Errorf("%s: %+v", c, q)
		}
	}
	// a cell with 8 answers of which only 3 qualify: 8 selected, shortage 0, core shortfall 3
	w := o2World(t, 8, 0)
	for tid, s := range w.sel {
		if strings.HasPrefix(tid, "memory-luna/") {
			n := 0
			fmt.Sscanf(tid[strings.LastIndex(tid, "/")+1:], "q%d", &n)
			if n > 3 {
				out := answer.Output{Abstained: true, Citations: []string{}}
				s.Output, s.AnswerSHA = out, out.AnswerSHA()
				w.sel[tid] = s
			}
		}
	}
	q := quota(func() judge.JudgePlan { x, _ := selectV2(t, w, v2Policy()); return x }(), "memory-luna")
	if q.Selected != 8 || q.Shortage != 0 || q.SelectedCore != 3 || q.EligibleCore != 3 || q.CoreShortfall() != 3 {
		t.Fatalf("%+v", q)
	}
}

func TestO2V2ShortagesAreRecordedNeverPaddedOrBorrowed(t *testing.T) {
	w := o2World(t, 12, 2)
	for tid := range w.sel { // raw keeps 5 answers
		n := 0
		fmt.Sscanf(tid[strings.LastIndex(tid, "/")+1:], "q%d", &n)
		if strings.HasPrefix(tid, "raw/") && n > 5 {
			delete(w.sel, tid)
		}
		if strings.HasPrefix(tid, "hybrid-luna/") { // hybrid-luna has no accepted answer at all
			delete(w.sel, tid)
		}
	}
	p, _ := selectV2(t, w, v2Policy())
	if q := quota(p, "raw"); q.Selected != 5 || q.Shortage != 3 {
		t.Errorf("raw %+v", q)
	}
	if q := quota(p, "hybrid-luna"); q.Selected != 0 || q.Shortage != 8 || q.Eligible != 0 {
		t.Errorf("hybrid-luna %+v", q)
	}
	if len(p.O2.Selected) != 8*3+5 || p.O2.Requested != 40 {
		t.Errorf("%d selected, requested %d", len(p.O2.Selected), p.O2.Requested)
	}
}

func TestO2V2IsDeterministicAndKeyed(t *testing.T) {
	w := o2World(t, 12, 2)
	a, _ := selectV2(t, w, v2Policy())
	b, _ := selectV2(t, w, v2Policy())
	if fmt.Sprint(a.O2) != fmt.Sprint(b.O2) || a.JudgePlanID != b.JudgePlanID {
		t.Fatal("not deterministic")
	}
	p, _ := w.build(t)
	other := judge.HMACKey("another-key-another-key-another-key-xx")
	pk, _, err := judge.BuildPlan(w.g, w.qs, w.sel, w.ap, w.id, other)
	if err != nil {
		t.Fatal(err)
	}
	meta := w.meta(pk)
	c, err := judge.SelectO2(pk, meta, v2Policy(), other)
	if err != nil || strings.Join(tasksOf(c), ",") == strings.Join(tasksOf(a), ",") {
		t.Fatalf("another key gave the same sample (%v)", err)
	}
	_ = p
}

// R1: the choice depends on structural metadata and the task, not on the answer text or citations
func TestO2V2DoesNotDependOnAnswerTextOrCitations(t *testing.T) {
	w := o2World(t, 12, 2)
	a, _ := selectV2(t, w, v2Policy())
	w2 := o2World(t, 12, 2)
	for tid, s := range w2.sel {
		if !s.Output.Abstained {
			out := answer.Output{Answer: "совсем другой текст " + tid + " с другой длиной", Citations: []string{"c001", "c002", "c003"}}
			s.Output, s.AnswerSHA = out, out.AnswerSHA()
			w2.sel[tid] = s
		}
	}
	b, _ := selectV2(t, w2, v2Policy())
	if strings.Join(tasksOf(a), ",") != strings.Join(tasksOf(b), ",") {
		t.Fatal("the selected tasks moved with the answer text")
	}
	if a.O2.PolicySHA != b.O2.PolicySHA || a.O2.SampleID == b.O2.SampleID {
		t.Fatal("a changed selected answer must change the sample binding and not the policy")
	}
	// two questions answered with identical text are both selectable
	w3 := o2World(t, 12, 2)
	for tid, s := range w3.sel {
		if !s.Output.Abstained {
			out := answer.Output{Answer: "один и тот же ответ", Citations: []string{"c001"}}
			s.Output, s.AnswerSHA = out, out.AnswerSHA()
			w3.sel[tid] = s
		}
	}
	c, _ := selectV2(t, w3, v2Policy())
	if q := quota(c, "raw"); q.Selected != 8 || q.SelectedCore < 6 {
		t.Fatalf("identical answers were deduplicated: %+v", q)
	}
}

func TestO2V2EmptyIsStructuralAndKeepsAPacketOutOfTheCore(t *testing.T) {
	w := o2World(t, 12, 0)
	p, _ := w.build(t)
	meta := w.meta(p)
	for _, l := range p.Links {
		if l.Cell == "raw" { // every raw answer reads as empty
			m := meta[l.BlindID]
			m.Empty = true
			meta[l.BlindID] = m
		}
	}
	s, err := judge.SelectO2(p, meta, v2Policy(), key)
	if err != nil {
		t.Fatal(err)
	}
	if q := quota(s, "raw"); q.Selected != 8 || q.SelectedCore != 0 || q.EligibleCore != 0 || q.CoreShortfall() != 6 {
		t.Fatalf("empty answers counted as core: %+v", q)
	}
}

func TestO2V2SpreadsCategoriesWithinACell(t *testing.T) {
	w := o2World(t, 12, 2)
	p, meta := selectV2(t, w, v2Policy())
	cats := map[string]bool{}
	for _, e := range p.O2.Selected {
		for _, l := range p.Links {
			if l.BlindID == e.BlindID && l.Cell == "raw" {
				cats[meta[l.BlindID].Category] = true
			}
		}
	}
	if len(cats) < 6 {
		t.Fatalf("raw cell covers %d of 6 categories: %v", len(cats), cats)
	}
}

func TestO2V2PolicyIdentityCoversEveryParameterAndDiffersFromV1(t *testing.T) {
	w := o2World(t, 12, 2)
	base, _ := selectV2(t, w, v2Policy())
	legacy, _ := selectV2(t, w, judge.O2Policy{N: 40})
	seen := map[string]string{"base": string(base.O2.PolicySHA), "v1": string(legacy.O2.PolicySHA)}
	for name, pol := range map[string]judge.O2Policy{
		"per cell": {Version: 2, Cells: fiveCells, PerCell: 7, Core: 6},
		"core":     {Version: 2, Cells: fiveCells, PerCell: 8, Core: 5},
		"cells":    {Version: 2, Cells: fiveCells[:4], PerCell: 8, Core: 6},
	} {
		s, _ := selectV2(t, w, pol)
		seen[name] = string(s.O2.PolicySHA)
	}
	uniq := map[string]bool{}
	for k, v := range seen {
		if uniq[v] {
			t.Errorf("%s shares its policy sha", k)
		}
		uniq[v] = true
	}
	// the cells are a set: their order is not part of the policy
	rev := v2Policy()
	rev.Cells = []string{"raw", "memory-terra", "memory-luna", "hybrid-terra", "hybrid-luna"}
	r, _ := selectV2(t, w, rev)
	if r.O2.PolicySHA != base.O2.PolicySHA || r.O2.SampleID != base.O2.SampleID {
		t.Error("cell order changed the policy or the sample")
	}
}

func TestO2V2ValidatesThePolicyAndTheMetadata(t *testing.T) {
	w := o2World(t, 12, 2)
	p, _ := w.build(t)
	meta := w.meta(p)
	mut := func(f func(*judge.O2Policy)) judge.O2Policy { x := v2Policy(); f(&x); return x }
	for name, pol := range map[string]judge.O2Policy{
		"unknown version":      mut(func(x *judge.O2Policy) { x.Version = 3 }),
		"v1 with cells":        {N: 10, Cells: fiveCells},
		"v1 with per cell":     {N: 10, PerCell: 8},
		"v1 with core":         {N: 10, Core: 2},
		"v2 without cells":     mut(func(x *judge.O2Policy) { x.Cells = nil }),
		"duplicate cell":       mut(func(x *judge.O2Policy) { x.Cells = []string{"raw", "raw"} }),
		"unknown cell":         mut(func(x *judge.O2Policy) { x.Cells = []string{"raw", "hybrid-lunaa"} }),
		"per cell zero":        mut(func(x *judge.O2Policy) { x.PerCell = 0 }),
		"core above per cell":  mut(func(x *judge.O2Policy) { x.Core = 9 }),
		"negative core":        mut(func(x *judge.O2Policy) { x.Core = -1 }),
		"n disagrees":          mut(func(x *judge.O2Policy) { x.N = 39 }),
		"overflowing per cell": mut(func(x *judge.O2Policy) { x.PerCell, x.Core = math.MaxInt/2, 1 }),
		"too many cells":       mut(func(x *judge.O2Policy) { x.Cells = append(append([]string{}, fiveCells...), make([]string, 20)...) }),
	} {
		if s, err := judge.SelectO2(p, meta, pol, key); err == nil || len(s.O2.Selected) != 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	// N equal to PerCell*len(Cells) is allowed
	if _, err := judge.SelectO2(p, meta, mut(func(x *judge.O2Policy) { x.N = 40 }), key); err != nil {
		t.Errorf("consistent N refused: %v", err)
	}
	// metadata cannot move a task into another cell
	moved := map[string]judge.StratumMeta{}
	for k, m := range meta {
		moved[k] = m
	}
	l := p.Links[0]
	m := moved[l.BlindID]
	m.Cell = "raw"
	if l.Cell == "raw" {
		m.Cell = "memory-luna"
	}
	moved[l.BlindID] = m
	if _, err := judge.SelectO2(p, moved, v2Policy(), key); err == nil {
		t.Error("metadata of another cell accepted")
	}
}

func TestO2V2ManifestRoundTripsAndATamperedAccountIsRefused(t *testing.T) {
	w := o2World(t, 12, 2)
	p, _ := w.build(t)
	meta := w.meta(p)
	s, err := judge.SelectO2(p, meta, v2Policy(), key)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s)
	var back judge.JudgePlan
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	_, ps := w.build(t)
	if _, err := judge.BuildO2(back, w.g, ps); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	back.O2.Cells[0].Selected++
	if _, err := judge.BuildO2(back, w.g, ps); err == nil {
		t.Fatal("a tampered cell account was accepted")
	}
}
