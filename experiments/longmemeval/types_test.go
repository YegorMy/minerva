package longmemeval

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestSyntheticRoundTrip(t *testing.T) {
	b, err := os.ReadFile("testdata/synthetic.json")
	if err != nil {
		t.Fatal(err)
	}
	var items []RawItem
	if err := json.Unmarshal(b, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d", len(items))
	}
	for _, it := range items {
		if err := it.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if string(items[0].Answer) != `"blue"` || string(items[1].Answer) != `42` {
		t.Fatalf("answers not kept typed: %s %s", items[0].Answer, items[1].Answer)
	}
	if items[0].IsAbstention() || !items[1].IsAbstention() {
		t.Fatal("abstention detection wrong")
	}
	if h := items[0].HaystackSessions[0][0].HasAnswer; h == nil || !*h {
		t.Fatal("has_answer lost")
	}
	if items[0].HaystackSessions[0][1].HasAnswer != nil {
		t.Fatal("absent has_answer must stay nil")
	}
	out, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	var again []RawItem
	if err := json.Unmarshal(out, &again); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again[1].Answer, items[1].Answer) {
		t.Fatal("answer changed on round trip")
	}
}

func TestPrivateRowKeepsTypedAnswer(t *testing.T) {
	row := PrivateRow{Schema: PrivateMapSchema, CaseID: "c_x", OriginalID: "syn-0002_abs", Abstention: true,
		Answer: json.RawMessage(`42`), Sessions: []PrivateSession{{OpaqueID: "s_y", OriginalID: "sA"}}}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var got PrivateRow
	if err := json.Unmarshal(b, &got); err != nil || string(got.Answer) != "42" || !got.Abstention {
		t.Fatalf("private row round trip: %v %s", err, b)
	}
}

// Model-visible types must not carry label or answer fields.
func TestModelVisibleTypesHaveNoLabels(t *testing.T) {
	for _, v := range []any{SourceNamespace{}, SourceSession{}, SourceTurn{}, QuestionRow{}} {
		b, _ := json.Marshal(v)
		for _, bad := range []string{"answer", "question_type", "original_", "has_answer", "abstention"} {
			if bytes.Contains(b, []byte(bad)) {
				t.Fatalf("%T exposes field %q: %s", v, bad, b)
			}
		}
	}
}

func TestSamplePlanValidate(t *testing.T) {
	if (SamplePlan{}).Validate() == nil {
		t.Fatal("empty plan must fail")
	}
}
