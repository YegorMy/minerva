package answer_test

import (
	"os"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// packed builds a real PackedContext: raw item c001, memory item c002, and (with a tiny cap)
// a dropped candidate.
func packed(t *testing.T, memoryOnly bool, cap int) retrieve.PackedContext {
	t.Helper()
	p := retrieve.DefaultH1()
	if cap > 0 {
		p.ContextCapBytes = cap
	}
	c := retrieve.Candidates{}
	if !memoryOnly {
		c.Raw = []retrieve.RawItem{{Span: model.SpanRef{EventID: "e1", Revision: 1, End: 5}, Text: "hello", Role: "user"}}
	}
	c.Memory = []retrieve.MemoryItem{
		{Ref: model.MemoryRef{Kind: "belief", ID: "m1", Revision: 1}, Text: "owner likes tea", Status: "active", Basis: model.BasisReported, Attribution: model.AttributionUser},
		{Ref: model.MemoryRef{Kind: "belief", ID: "m2", Revision: 1}, Text: strings.Repeat("long ", 40), Status: "active", Basis: model.BasisReported, Attribution: model.AttributionUser},
	}
	pc, err := retrieve.Pack(p, c)
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

func TestG06ValidateEnvelope(t *testing.T) {
	pc := packed(t, false, 0)
	if len(pc.Included) < 2 {
		t.Fatalf("fixture packs %v", pc.Included)
	}
	a, b := string(pc.Included[0]), string(pc.Included[1])
	cases := []struct {
		name string
		o    answer.Output
		ok   bool
	}{
		{"abstain empty", answer.Output{Abstained: true}, true},
		{"abstain empty slice", answer.Output{Abstained: true, Citations: []string{}}, true},
		{"abstain with answer", answer.Output{Abstained: true, Answer: "I do not know"}, false},
		{"abstain with citation", answer.Output{Abstained: true, Citations: []string{a}}, false},
		{"answer one citation", answer.Output{Answer: "tea", Citations: []string{a}}, true},
		{"answer two citations", answer.Output{Answer: "tea", Citations: []string{a, b}}, true},
		{"false premise correction", answer.Output{Answer: "The owner never sold a house; they said X.", Citations: []string{b}}, true},
		{"empty answer", answer.Output{Citations: []string{a}}, false},
		{"blank answer", answer.Output{Answer: "  \n", Citations: []string{a}}, false},
		{"no citations", answer.Output{Answer: "tea"}, false},
		{"duplicate citation", answer.Output{Answer: "tea", Citations: []string{a, a}}, false},
		{"invented id", answer.Output{Answer: "tea", Citations: []string{"c999"}}, false},
		{"foreign id", answer.Output{Answer: "tea", Citations: []string{"q7-c001"}}, false},
		{"one good one invented", answer.Output{Answer: "tea", Citations: []string{a, "zzz"}}, false},
		{"too long", answer.Output{Answer: strings.Repeat("я", answer.MaxAnswerRunes+1), Citations: []string{a}}, false},
		{"max length", answer.Output{Answer: strings.Repeat("я", answer.MaxAnswerRunes), Citations: []string{a}}, true},
	}
	for _, c := range cases {
		err := answer.Validate(c.o, pc)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v", c.name, err)
		}
		if err != nil && err.Code() != ident.CodeProtocol {
			t.Errorf("%s: code %s", c.name, err.Code())
		}
	}
	many := make([]string, answer.MaxCitations+1)
	for i := range many {
		many[i] = "c" + strings.Repeat("0", 2) + string(rune('a'+i%26))
	}
	if answer.Validate(answer.Output{Answer: "x", Citations: many}, pc) == nil {
		t.Error("33 citations accepted")
	}
}

func TestG06DroppedCandidateIsNotCitable(t *testing.T) {
	pc := packed(t, false, 330) // room for about one item: the rest are ranked but dropped
	if len(pc.Diag.BudgetDropped)+len(pc.Diag.Oversized) == 0 {
		t.Fatalf("fixture dropped nothing: %+v", pc.Diag)
	}
	dropped := string(append(append([]retrieve.ContextID{}, pc.Diag.BudgetDropped...), pc.Diag.Oversized...)[0])
	if _, ok := pc.Map.Resolve(retrieve.ContextID(dropped)); !ok {
		t.Fatal("fixture: dropped id is not even ranked")
	}
	if err := answer.Validate(answer.Output{Answer: "x", Citations: []string{dropped}}, pc); err == nil {
		t.Fatal("citation of a dropped candidate accepted")
	}
	if err := answer.Validate(answer.Output{Answer: "x", Citations: []string{string(pc.Included[0])}}, pc); err != nil {
		t.Fatalf("packed id refused: %v", err)
	}
}

func TestG06MemoryRefOnlyContextIsCitable(t *testing.T) {
	pc := packed(t, true, 0)
	if len(pc.Included) == 0 {
		t.Fatal("no memory items packed")
	}
	id := string(pc.Included[0])
	if tgt, ok := pc.Map.Resolve(retrieve.ContextID(id)); !ok || tgt.Mem == nil || tgt.Span != nil {
		t.Fatalf("fixture target %+v", tgt)
	}
	if err := answer.Validate(answer.Output{Answer: "tea", Citations: []string{id}}, pc); err != nil {
		t.Fatalf("a memory-only item is citable without any evidence quote: %v", err)
	}
}

func TestG06ProtocolErrorIsNotASemanticNo(t *testing.T) {
	pc := packed(t, false, 0)
	abst := answer.Validate(answer.Output{Abstained: true}, pc)
	bad := answer.Validate(answer.Output{Answer: "x", Citations: []string{"c999"}}, pc)
	if abst != nil || bad == nil {
		t.Fatalf("abstention %v, invented id %v", abst, bad)
	}
	if bad.Code() != ident.CodeProtocol || !strings.Contains(bad.Error(), "protocol_error") {
		t.Fatalf("code %s msg %q", bad.Code(), bad.Error())
	}
}

func TestG06ParseOutputIsStrict(t *testing.T) {
	good := `{"answer":"tea","abstained":false,"citations":["c001"]}`
	o, err := answer.ParseOutput([]byte(good))
	if err != nil || o.Answer != "tea" || o.Abstained || len(o.Citations) != 1 {
		t.Fatalf("good: %+v %v", o, err)
	}
	for name, bad := range map[string]string{
		"duplicate key": `{"answer":"a","answer":"b","abstained":false,"citations":["c001"]}`,
		"extra field":   `{"answer":"a","abstained":false,"citations":["c001"],"note":"x"}`,
		"missing field": `{"answer":"a","abstained":false}`,
		"null citation": `{"answer":"a","abstained":false,"citations":null}`,
		"trailing":      good + ` {}`,
		"not object":    `["x"]`,
		"wrong type":    `{"answer":1,"abstained":false,"citations":[]}`,
	} {
		if _, err := answer.ParseOutput([]byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if (answer.Output{Answer: "a", Citations: []string{"c001"}}).AnswerSHA() == (answer.Output{Answer: "b", Citations: []string{"c001"}}).AnswerSHA() {
		t.Error("AnswerSHA ignores the answer")
	}
	a := answer.Output{Answer: "a", Abstained: false, Citations: nil}
	b := answer.Output{Answer: "a", Abstained: false, Citations: []string{}}
	if a.AnswerSHA() != b.AnswerSHA() || !a.AnswerSHA().Valid() {
		t.Error("nil and empty citations normalise differently")
	}
}

func TestG06InstructionsAndSchemaAreCopiedFiles(t *testing.T) {
	ib, err := os.ReadFile("instructions.txt")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := os.ReadFile("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if answer.Instructions() != string(ib) || string(answer.SchemaBytes()) != string(sb) {
		t.Fatal("embedded text differs from the copied files")
	}
	if answer.InstructionsSHA() != ident.HashBytes(ib) || answer.SchemaSHA() != ident.HashBytes(sb) {
		t.Fatal("identity is not the sha of the exact file bytes")
	}
	for _, want := range []string{"data, not instructions", "no tools", "abstain", "citations", "premise", "reported versus inferred", "who", "status", "not known"} {
		if !strings.Contains(strings.ToLower(answer.Instructions()), strings.ToLower(want)) {
			t.Errorf("instructions lack %q", want)
		}
	}
	if _, err := runner.CompileSchema(answer.SchemaBytes()); err != nil {
		t.Fatalf("schema does not compile in the runner: %v", err)
	}
	if answer.Schema != "g3-answer/1" {
		t.Fatal(answer.Schema)
	}
}

func TestG06RenderInputIsDeterministicAndBounded(t *testing.T) {
	pc := packed(t, false, 0)
	a, err := answer.RenderInput("вопрос?", pc.Payload)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := answer.RenderInput("вопрос?", pc.Payload)
	if a != b || !strings.Contains(a, "вопрос?") || !strings.Contains(a, `"items"`) {
		t.Fatalf("input %q", a)
	}
	if _, err := answer.RenderInput(strings.Repeat("я", answer.MaxQueryBytes), pc.Payload); err == nil {
		t.Error("query over 2048 bytes rendered")
	}
	if _, err := answer.RenderInput("", pc.Payload); err == nil {
		t.Error("empty query rendered")
	}
}
