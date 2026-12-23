package judge_test

import (
	"bytes"
	"fmt"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/experiments/g3/suite"
)

const (
	goldSentinel = "GOLD-SENTINEL-judge"
	labelPath    = "/Users/someone/secret-cell-path"
)

var key = judge.HMACKey("0123456789abcdef0123456789abcdef-secret")

type lookup struct {
	gold map[question.OpaqueID]suite.Gold
	cat  map[question.OpaqueID]string
	sup  map[question.OpaqueID][]string
}

func (l lookup) Gold(id question.OpaqueID) (suite.Gold, bool) { g, ok := l.gold[id]; return g, ok }
func (l lookup) Category(id question.OpaqueID) (string, bool) { c, ok := l.cat[id]; return c, ok }
func (l lookup) SupportText(id question.OpaqueID) ([]string, error) {
	return l.sup[id], nil
}

type world struct {
	g     lookup
	qs    []question.Question
	sel   map[string]answer.SelectedAnswer
	ap    answer.AnswerPlan
	id    judge.JudgeIdentity
	cells []store.CellKey
}

func h(s string) ident.SHA256 { return ident.HashBytes([]byte(s)) }

func cellOf(k store.CellKey) string {
	if k.Arm == store.ArmRaw {
		return "raw"
	}
	return string(k.Arm) + "-" + string(k.Extractor)
}

// newWorld: nq questions x all five cal cells, every answer selected. Question 1 and 2 are
// both answered with the same abstention in every cell (equal AnswerSHA, different tasks).
func newWorld(t testing.TB, nq int) *world {
	t.Helper()
	w := &world{g: lookup{gold: map[question.OpaqueID]suite.Gold{}, cat: map[question.OpaqueID]string{}, sup: map[question.OpaqueID][]string{}},
		sel: map[string]answer.SelectedAnswer{}, cells: store.CalCells(), id: judge.DefaultIdentity([]byte(`{"profile":"haiku"}`))}
	cats := []string{"user_fact", "assistant_statement", "update", "temporal", "absent", "aggregation"}
	for i := 0; i < nq; i++ {
		id := question.OpaqueID(fmt.Sprintf("q%03d", i+1))
		ans := "answerable"
		cat := cats[i%len(cats)]
		if cat == "absent" {
			ans = "absent_no_support"
		}
		w.qs = append(w.qs, question.Question{ID: id, Query: fmt.Sprintf("Вопрос номер %d?", i+1)})
		w.g.gold[id] = suite.Gold{ID: id, Answerability: ans, Required: []string{fmt.Sprintf("%s required %d", goldSentinel, i+1)}, Prohibited: []string{"prohibited " + goldSentinel}}
		w.g.cat[id] = cat
		w.g.sup[id] = []string{"support text for " + string(id)}
	}
	for ci, c := range w.cells {
		for i, q := range w.qs {
			tid := answer.TaskIDFor(cellOf(c), string(q.ID))
			out := answer.Output{Answer: fmt.Sprintf("ответ %s вариант %d", q.ID, ci), Citations: []string{"c001", "c002"}}
			if i < 2 {
				out = answer.Output{Abstained: true, Citations: []string{}}
			}
			w.sel[tid] = answer.SelectedAnswer{TaskID: tid, AttemptID: tid + "/a1", OutputSHA: h("raw:" + tid), AnswerSHA: out.AnswerSHA(), Output: out}
			w.ap.Tasks = append(w.ap.Tasks, answer.PlanTask{TaskID: tid, Cell: c, Question: q.ID, State: answer.StateAccepted})
		}
	}
	w.ap.PlanID = h("answer-plan")
	w.ap.Suite = question.SuitePin{Split: "cal", Denominator: nq}
	return w
}

func (w *world) build(t testing.TB) (judge.JudgePlan, []judge.BlindPacket) {
	t.Helper()
	p, ps, err := judge.BuildPlan(w.g, w.qs, w.sel, w.ap, w.id, key)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	return p, ps
}

func (w *world) meta(p judge.JudgePlan) map[string]judge.StratumMeta {
	m := map[string]judge.StratumMeta{}
	for _, l := range p.Links {
		sel := w.sel[l.TaskID]
		qid := ""
		for _, t := range w.ap.Tasks {
			if t.TaskID == l.TaskID {
				qid = string(t.Question)
			}
		}
		g := w.g.gold[question.OpaqueID(qid)]
		m[l.BlindID] = judge.StratumMeta{Cell: l.Cell, Category: w.g.cat[question.OpaqueID(qid)], Answerability: g.Answerability, Abstained: sel.Output.Abstained}
	}
	return m
}

// runLedger snapshots the actual per-attempt accounting without a second ledger.
func runLedger(t testing.TB, dir string) string {
	t.Helper()
	d, e := rundb.OpenReadOnly(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	var b bytes.Buffer
	if e = d.ExportLedger(&b); e != nil {
		t.Fatal(e)
	}
	return b.String()
}
