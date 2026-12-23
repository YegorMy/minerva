package judge_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/suite"
)

func TestG10BlindPacketIsAnAllowlist(t *testing.T) {
	var keys []string
	rt := reflect.TypeOf(judge.BlindPacket{})
	for i := 0; i < rt.NumField(); i++ {
		keys = append(keys, rt.Field(i).Tag.Get("json"))
	}
	sort.Strings(keys)
	want := []string{"abstained", "answer", "answerability", "blind_id", "prohibited_claims", "query", "required_claims", "rubric"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("BlindPacket fields %v, allowlist %v", keys, want)
	}
	w := newWorld(t, 6)
	_, ps := w.build(t)
	if len(ps) != 30 {
		t.Fatalf("%d packets", len(ps))
	}
	for _, p := range ps {
		// the rubric is fixed policy text (it says "verdict" by design); the leak words apply to the rest
		nr := p
		nr.Rubric = ""
		b, _ := json.Marshal(nr)
		low := strings.ToLower(string(b))
		for _, leak := range []string{"memory-terra", "memory-luna", "hybrid", "raw/", "terra", "luna", "extractor", "attempt", "citation", "c001", "c002", "verdict", "task", "q001/", "/a1", "payload", "store"} {
			if strings.Contains(low, strings.ToLower(leak)) {
				t.Errorf("blind packet leaks %q: %s", leak, b)
			}
		}
		if !strings.HasPrefix(p.BlindID, "b-") || len(p.BlindID) < 10 || strings.Contains(p.BlindID, "q0") {
			t.Errorf("blind id %q", p.BlindID)
		}
		if p.Rubric == "" || p.Query == "" || (!p.Abstained && p.Answer == "") || len(p.Required) == 0 {
			t.Errorf("incomplete packet %+v", p)
		}
		if p.Abstained && p.Answer != "" {
			t.Errorf("abstention carries text: %+v", p)
		}
	}
}

func TestG10BlindIDsAreKeyedAndOrderIsShuffled(t *testing.T) {
	w := newWorld(t, 6)
	p1, ps1 := w.build(t)
	p2, ps2 := w.build(t)
	if !reflect.DeepEqual(ps1, ps2) || p1.JudgePlanID != p2.JudgePlanID || !p1.JudgePlanID.Valid() {
		t.Fatal("same inputs, different plan")
	}
	other, _, err := judge.BuildPlan(w.g, w.qs, w.sel, w.ap, w.id, judge.HMACKey("another-private-key-another-private-key"))
	if err != nil {
		t.Fatal(err)
	}
	if other.Links[0].BlindID == p1.Links[0].BlindID && other.Links[1].BlindID == p1.Links[1].BlindID {
		t.Fatal("blind ids ignore the key")
	}
	if other.SeedCommitment == p1.SeedCommitment || p1.SeedCommitment != key.Commitment() || !p1.SeedCommitment.Valid() {
		t.Fatal("seed commitment")
	}
	pj, _ := json.Marshal(p1)
	if strings.Contains(string(pj), string(key)) {
		t.Fatal("the private key is inside the plan")
	}
	// packet order follows the keyed blind id, not the task order
	ids := make([]string, len(ps1))
	for i, p := range ps1 {
		ids[i] = p.BlindID
	}
	if !sort.StringsAreSorted(ids) {
		t.Fatal("packets are not in blind-id order")
	}
	var byTask []string
	for _, l := range p1.Links {
		byTask = append(byTask, l.TaskID)
	}
	if sort.StringsAreSorted(byTask) && len(byTask) > 3 {
		// links follow packet order, so a task-sorted list would mean no shuffle at all
		t.Fatal("links/packets are in task order")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatal("duplicate blind id")
		}
		seen[id] = true
	}
}

func TestG10IdenticalAbstentionsAreDistinctJudgeTasks(t *testing.T) {
	w := newWorld(t, 4)
	p, _ := w.build(t)
	if len(p.JudgeTaskIDs) != 20 || len(p.Links) != 20 {
		t.Fatalf("tasks %d links %d", len(p.JudgeTaskIDs), len(p.Links))
	}
	seen := map[string]bool{}
	sha := map[ident.SHA256]int{}
	for _, k := range p.JudgeTaskIDs {
		if seen[k] {
			t.Fatalf("duplicate judge task %s", k)
		}
		seen[k] = true
	}
	for _, l := range p.Links {
		sha[l.AnswerSHA]++
		want := judge.JudgeTaskKey(p.AnswerPlanID, l.TaskID, p.Judge.ID(), l.AnswerSHA)
		if !seen[want] {
			t.Errorf("link %s has no judge task key", l.TaskID)
		}
	}
	var abst ident.SHA256 = (answer.Output{Abstained: true}).AnswerSHA()
	if sha[abst] != 10 {
		t.Fatalf("expected 10 equal abstentions (2 questions x 5 cells), got %d", sha[abst])
	}
	// the key is by task, judge identity and answer, nothing else
	k1 := judge.JudgeTaskKey(h("p"), "raw/q001", h("j"), h("a"))
	if k1 == judge.JudgeTaskKey(h("p"), "raw/q002", h("j"), h("a")) || k1 == judge.JudgeTaskKey(h("p"), "raw/q001", h("j2"), h("a")) ||
		k1 == judge.JudgeTaskKey(h("p"), "raw/q001", h("j"), h("a2")) || k1 == judge.JudgeTaskKey(h("p2"), "raw/q001", h("j"), h("a")) {
		t.Fatal("judge task key ignores a component")
	}
}

func TestG10PlanRejectsStaleOrMismatchedInputs(t *testing.T) {
	cases := map[string]func(*world){
		"stale answer sha": func(w *world) {
			id := answer.TaskIDFor("raw", "q003")
			s := w.sel[id]
			s.Output.Answer += " (edited)"
			w.sel[id] = s
		},
		"foreign task":     func(w *world) { s := w.sel[answer.TaskIDFor("raw", "q003")]; s.TaskID = "other"; w.sel["other"] = s },
		"missing gold":     func(w *world) { delete(w.g.gold, "q003") },
		"missing query":    func(w *world) { w.qs = append(w.qs[:2], w.qs[3:]...) },
		"gold id differs":  func(w *world) { g := w.g.gold["q003"]; g.ID = "q999"; w.g.gold["q003"] = g },
		"no category":      func(w *world) { delete(w.g.cat, "q003") },
		"unknown category": func(w *world) { w.g.cat["q003"] = "mystery" },
		"selected key mismatch": func(w *world) {
			s := w.sel[answer.TaskIDFor("raw", "q003")]
			s.TaskID = answer.TaskIDFor("raw", "q004")
			w.sel[answer.TaskIDFor("raw", "q003")] = s
		},
	}
	for name, mod := range cases {
		w := newWorld(t, 5)
		mod(w)
		if _, _, err := judge.BuildPlan(w.g, w.qs, w.sel, w.ap, w.id, key); err == nil {
			t.Errorf("%s: plan built", name)
		}
	}
	w := newWorld(t, 5)
	if _, _, err := judge.BuildPlan(w.g, w.qs, w.sel, w.ap, w.id, judge.HMACKey("short")); err == nil {
		t.Error("a short key was accepted")
	}
	// tasks without a selected answer stay in the answer plan and simply get no packet
	delete(w.sel, answer.TaskIDFor("raw", "q003"))
	p, ps, err := judge.BuildPlan(w.g, w.qs, w.sel, w.ap, w.id, key)
	if err != nil || len(ps) != 24 || len(p.Links) != 24 {
		t.Fatalf("missing selected answer: %d packets %v", len(ps), err)
	}
}

func TestG10LinksBindAnswerGoldAndPacket(t *testing.T) {
	w := newWorld(t, 4)
	p, ps := w.build(t)
	byBlind := map[string]judge.BlindPacket{}
	for _, x := range ps {
		byBlind[x.BlindID] = x
	}
	for _, l := range p.Links {
		pk := byBlind[l.BlindID]
		b, _ := json.Marshal(pk)
		if l.PacketSHA != ident.HashBytes(b) || !l.GoldSHA.Valid() || !l.AttemptSHA.Valid() || l.AnswerPlanID != w.ap.PlanID || l.AnswerSHA != w.sel[l.TaskID].AnswerSHA || l.Cell == "" {
			t.Errorf("link %+v", l)
		}
	}
	w.g.gold["q002"] = suiteGold(w, "q002", "changed required claim")
	p2, _ := w.build(t)
	if p2.JudgePlanID == p.JudgePlanID {
		t.Fatal("changed gold, same judge plan")
	}
	w2 := newWorld(t, 4)
	w2.id.RubricSetSHA = h("other rubric")
	if p3, _ := w2.build(t); p3.JudgePlanID == p.JudgePlanID || p3.Judge.ID() == p.Judge.ID() {
		t.Fatal("changed judge identity, same plan")
	}
	if p.BudgetScope != judge.BudgetScope || judge.CallsCap != 705 || judge.MaxAttempts != 3 {
		t.Fatalf("scope %q", p.BudgetScope)
	}
}

func TestG10O2SampleIsSealedBeforeLabelsAndStratified(t *testing.T) {
	w := newWorld(t, 6)
	p, ps := w.build(t)
	if len(p.O2.Selected) != 0 {
		t.Fatal("sample exists before it is selected")
	}
	sealed, err := judge.SelectO2(p, w.meta(p), judge.O2Policy{N: 15}, key)
	if err != nil {
		t.Fatal(err)
	}
	m := sealed.O2
	if len(m.Selected) != 15 || m.Requested != 15 || m.Available != 30 || !m.SampleID.Valid() || !m.PolicySHA.Valid() || m.AnswerPlanID != p.AnswerPlanID || m.SeedCommitment != p.SeedCommitment {
		t.Fatalf("manifest %+v", m)
	}
	if sealed.JudgePlanID == p.JudgePlanID {
		t.Fatal("sealing the sample must change the plan id")
	}
	again, _ := judge.SelectO2(p, w.meta(p), judge.O2Policy{N: 15}, key)
	if !reflect.DeepEqual(again.O2, m) {
		t.Fatal("selection is not deterministic")
	}
	// every cell is represented; metadata strata, not verdicts, drive the choice
	cells := map[string]int{}
	link := map[string]judge.PacketLink{}
	for _, l := range p.Links {
		link[l.BlindID] = l
	}
	for _, e := range m.Selected {
		l, ok := link[e.BlindID]
		if !ok || l.TaskID != e.AnswerTaskID || l.AnswerSHA != e.AnswerSHA {
			t.Fatalf("entry %+v does not match its link", e)
		}
		cells[l.Cell]++
	}
	if len(cells) != 5 {
		t.Fatalf("cells in sample: %v", cells)
	}
	// fewer packets than requested is recorded, not padded
	small, err := judge.SelectO2(p, w.meta(p), judge.O2Policy{N: 100}, key)
	if err != nil || len(small.O2.Selected) != 30 || small.O2.Requested != 100 || small.O2.Available != 30 {
		t.Fatalf("short sample: %+v %v", small.O2, err)
	}
	if _, err := judge.SelectO2(p, w.meta(p), judge.O2Policy{N: 0}, key); err == nil {
		t.Fatal("empty sample")
	}
	if _, err := judge.SelectO2(sealed, w.meta(p), judge.O2Policy{N: 15}, key); err == nil {
		t.Fatal("a sealed sample was replaced")
	}
	// O2 packets: blind packet + fixed gold support, nothing from citations or cells
	o2, err := judge.BuildO2(sealed, w.g, ps)
	if err != nil || len(o2) != 15 {
		t.Fatalf("O2 packets %d %v", len(o2), err)
	}
	for _, x := range o2 {
		b, _ := json.Marshal(x)
		if len(x.SupportText) != 1 || !strings.HasPrefix(x.SupportText[0], "support text for q") {
			t.Errorf("support %v", x.SupportText)
		}
		for _, leak := range []string{"raw", "memory-", "hybrid", "terra", "c001", "citation", "attempt"} {
			if strings.Contains(string(b), leak) {
				t.Errorf("O2 packet leaks %q: %s", leak, b)
			}
		}
	}
	// a sample entry that does not match its link is refused
	bad := sealed
	bad.O2.Selected = append([]judge.SampleEntry{}, m.Selected...)
	bad.O2.Selected[0].AnswerSHA = h("stale")
	if _, err := judge.BuildO2(bad, w.g, ps); err == nil {
		t.Fatal("stale sample entry accepted")
	}
	bad.O2.Selected[0] = judge.SampleEntry{BlindID: "b-unknown", AnswerTaskID: "x", AnswerSHA: h("x")}
	if _, err := judge.BuildO2(bad, w.g, ps); err == nil {
		t.Fatal("unknown blind id accepted")
	}
}

func suiteGold(w *world, id, required string) suite.Gold {
	g := w.g.gold[question.OpaqueID(id)]
	g.Required = []string{required}
	return g
}
