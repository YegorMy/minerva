package harness

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

type answerBackend struct{ output []byte }

func (answerBackend) Profile() runner.Profile { return readerBackend{}.Profile() }
func (b answerBackend) Generate(context.Context, runner.Request) runner.Completion {
	return runner.Completion{Status: runner.StatusOK, Content: b.output}
}

func prepareFixture(t *testing.T) (*Snapshot, Unit, *PreparedAnswer) {
	t.Helper()
	d := filepath.Join(t.TempDir(), "export")
	writeSnapshot(t, d, true)
	s, err := OpenSnapshot(d)
	if err != nil {
		t.Fatal(err)
	}
	us, err := s.RawUnits(context.Background(), []string{"c1"}, retrieval.DefaultProjection())
	if err != nil {
		t.Fatal(err)
	}
	var u Unit
	for _, candidate := range us {
		if candidate.Sources[0].EventID == "e1" {
			u = candidate
		}
	}
	p, err := Pack([]Unit{u}, []float64{1}, MaxMemoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	a, err := PrepareAnswer(AnswerOptions{TaskID: "arm-A-private-task", AttemptID: "attempt-private", Question: "What is described?",
		Packed: p, Profile: answerBackend{}.Profile(), Current: s, ContextIDs: []string{"c1"}})
	if err != nil {
		t.Fatal(err)
	}
	return s, u, a
}

func TestAnswerRoundTripAndInvalidEnvelopes(t *testing.T) {
	s, u, p := prepareFixture(t)
	for _, tc := range []struct {
		name   string
		answer Answer
		ok     bool
	}{
		{"supported-shape", Answer{Answer: "A red bridge.", Citations: u.Sources}, true},
		{"abstain", Answer{Abstained: true, Citations: []model.SpanRef{}}, true},
		{"uncited", Answer{Answer: "A red bridge.", Citations: []model.SpanRef{}}, false},
		{"blank", Answer{Answer: " ", Citations: u.Sources}, false},
		{"abstain-with-answer", Answer{Answer: "Maybe red", Abstained: true, Citations: []model.SpanRef{}}, false},
		{"abstain-with-citation", Answer{Abstained: true, Citations: u.Sources}, false},
		{"duplicate-citation", Answer{Answer: "A bridge.", Citations: append(append([]model.SpanRef{}, u.Sources...), u.Sources...)}, false},
		{"canonical-but-not-supplied", Answer{Answer: "Another fact.", Citations: []model.SpanRef{{EventID: "e2", Revision: 1, PartIndex: 0, Start: 0, End: len("Второй факт.")}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := answerBackend{output: mustJSON(t, tc.answer)}
			r, err := runner.Run(context.Background(), b, p.Request())
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.Validate(r, s)
			if tc.name == "duplicate-citation" && !errors.Is(err, ErrDuplicateCitation) {
				t.Fatalf("duplicate not classified: %v", err)
			}
			if (err == nil) != tc.ok {
				t.Fatalf("status=%s valid=%v want=%v", r.Status, err == nil, tc.ok)
			}
		})
	}
}

func TestAnswerBoundToRequestAndSnapshot(t *testing.T) {
	s, u, p := prepareFixture(t)
	b := answerBackend{output: mustJSON(t, Answer{Answer: "Bridge.", Citations: u.Sources})}
	r, err := runner.Run(context.Background(), b, p.Request())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Validate(r, s); err != nil {
		t.Fatal(err)
	}
	changed := p.Request()
	changed.Input = `{"question":"different","context":{"memory":[]}}`
	other, err := runner.Run(context.Background(), b, changed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Validate(other, s); err == nil {
		t.Fatal("different request with same IDs accepted")
	}
	other = r
	other.AttemptID = "another-attempt"
	if _, err := p.Validate(other, s); err == nil {
		t.Fatal("wrong attempt accepted")
	}
	other = r
	other.Status = runner.StatusUnknown
	if _, err := p.Validate(other, s); err == nil {
		t.Fatal("unknown treated as answer")
	}
	d := filepath.Join(t.TempDir(), "deleted")
	writeSnapshot(t, d, false)
	current, err := OpenSnapshot(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Validate(r, current); err == nil {
		t.Fatal("late answer accepted after snapshot changed")
	}
	// Content tuples alone do not bind snapshot name, context membership or wire metadata.
	same := filepath.Join(t.TempDir(), "same-content")
	writeSnapshot(t, same, true)
	ex, err := artifact.ReadExport(same)
	if err != nil {
		t.Fatal(err)
	}
	ex.Manifest.SnapshotID = "new-snapshot-with-same-tuples"
	mustWrite(t, filepath.Join(same, artifact.ManifestName), mustJSON(t, ex.Manifest))
	current, err = OpenSnapshot(same)
	if err != nil {
		t.Fatal(err)
	}
	if current.SourceSHA256() != s.SourceSHA256() {
		t.Fatal("fixture changed source content")
	}
	if _, err := p.Validate(r, current); err == nil {
		t.Fatal("late answer accepted against a different manifest with unchanged tuples")
	}
}

func TestAnswerFramingIsArmIndependentAndPrivateFieldsStayOut(t *testing.T) {
	s, raw, preparedC := prepareFixture(t)
	derived := raw
	derived.ID = "secret-storage-unit"
	derived.Text = "A red bridge was described."
	derived.Sources = append([]model.SpanRef(nil), raw.Sources...)
	derived.Sources[0].PartSHA256 = strings.Repeat("a", 64) // deliberately wrong diagnostic, stripped by Pack
	derived.Derived = &Metadata{Basis: "reported", RecordKind: "fact", Subject: "bridge", Attribution: "user"}
	packed, err := Pack([]Unit{derived}, []float64{1}, MaxMemoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	a, err := PrepareAnswer(AnswerOptions{TaskID: "arm-B-private-task", AttemptID: "attempt-private", Question: "What is described?",
		Packed: packed, Profile: answerBackend{}.Profile(), Current: s, ContextIDs: []string{"c1"}})
	if err != nil {
		t.Fatal(err)
	}
	ra, rc := a.Request(), preparedC.Request()
	if ra.Instructions != rc.Instructions || string(ra.Schema) != string(rc.Schema) || ra.Limits != rc.Limits {
		t.Fatal("arm-dependent answer protocol")
	}
	for _, secret := range []string{"arm-B", "private-task", "attempt-private", "secret-storage-unit", "part_sha256", "quote"} {
		if strings.Contains(ra.Input, secret) {
			t.Fatalf("private field in input: %s", secret)
		}
	}
	var input answerInput
	if err := json.Unmarshal([]byte(ra.Input), &input); err != nil {
		t.Fatal(err)
	}
	if string(input.Context) != string(packed.Payload) {
		t.Fatal("memory changed while framing")
	}
	ra.Schema[0] = '!'
	if a.Request().Schema[0] == '!' {
		t.Fatal("caller mutated prepared schema")
	}
}

func TestPrepareAnswerRefusesInjectedFieldsAndWrongScope(t *testing.T) {
	s, u, _ := prepareFixture(t)
	p, err := Pack([]Unit{u}, []float64{1}, MaxMemoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	o := AnswerOptions{TaskID: "t", AttemptID: "a", Question: "q", Packed: p, Profile: answerBackend{}.Profile(), Current: s, ContextIDs: []string{"c2"}}
	if _, err := PrepareAnswer(o); err == nil {
		t.Fatal("out-of-scope memory supplied")
	}
	o.ContextIDs = []string{"c1"}
	p.Payload = []byte(`{"memory":[{"text":"x","sources":[],"quote":"private source"}]}`)
	p.SHA256 = artifact.SHA256Hex(p.Payload)
	o.Packed = p
	if _, err := PrepareAnswer(o); err == nil {
		t.Fatal("injected quote accepted")
	}
	o.Packed, _ = Pack([]Unit{}, []float64{}, MaxMemoryBytes)
	// JSON escaping must not make a legal question exceed the request's input limit.
	o.Question = strings.Repeat("\x01", MaxQuestionBytes)
	prepared, err := PrepareAnswer(o)
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared.Request().Input) > prepared.Request().Limits.MaxInputBytes {
		t.Fatal("input cap ignores JSON escaping")
	}
}
