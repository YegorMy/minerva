package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func rawUnit(id, text string) Unit {
	return Unit{ID: id, Text: text, Sources: []model.SpanRef{{EventID: "event-1", Revision: 1, PartIndex: 0, Start: 0, End: 1}}}
}

func TestPackFullBytesAndNoFiveHitCutoff(t *testing.T) {
	var units []Unit
	var scores []float64
	for _, id := range []string{"f", "e", "d", "c", "b", "a"} {
		units = append(units, rawUnit(id, "ёж <&> \"line\"\n\u2028"))
		scores = append(scores, 1)
	}
	out, err := Pack(units, scores, MaxMemoryBytes)
	if err != nil || len(out.IncludedIDs) != 6 || strings.Join(out.IncludedIDs, "") != "abcdef" {
		t.Fatalf("pack/order: %v %+v", err, out)
	}
	if units[0].ID != "f" || bytes.HasSuffix(out.Payload, []byte{'\n'}) || bytes.Contains(out.Payload, []byte(`\u003c`)) {
		t.Fatal("input mutated or unexpected framing")
	}
	var payload struct {
		Memory []struct {
			Text string `json:"text"`
		} `json:"memory"`
	}
	if json.Unmarshal(out.Payload, &payload) != nil || payload.Memory[0].Text != units[0].Text {
		t.Fatal("text was normalized")
	}
	sum := sha256.Sum256(out.Payload)
	if out.SHA256 != hex.EncodeToString(sum[:]) || out.PackedTextBytes != len(units[0].Text)*6 {
		t.Fatal("byte accounting differs")
	}
	exact, err := Pack(units, scores, len(out.Payload))
	if err != nil || !bytes.Equal(out.Payload, exact.Payload) {
		t.Fatal("exact-fit budget failed")
	}
	short, err := Pack(units, scores, len(out.Payload)-1)
	if err != nil || len(short.IncludedIDs) != 5 || len(short.BudgetDroppedIDs) != 1 {
		t.Fatal("container/metadata bytes missing from budget")
	}
}

func TestPackSkipsWholeUnitsAndContinues(t *testing.T) {
	units := []Unit{rawUnit("oversized", strings.Repeat("x", 9000)), rawUnit("first", "short"), rawUnit("drop", strings.Repeat("x", 80)), rawUnit("last", "last")}
	want, err := Pack([]Unit{units[1], units[3]}, []float64{3, 1}, MaxMemoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Pack(units, []float64{4, 3, 2, 1}, len(want.Payload))
	if err != nil || !bytes.Equal(out.Payload, want.Payload) || !reflect.DeepEqual(out.OversizedIDs, []string{"oversized"}) || !reflect.DeepEqual(out.BudgetDroppedIDs, []string{"drop"}) {
		t.Fatalf("skip/continue: %v %+v", err, out)
	}
}

func TestDerivedPayloadAllowlistAndMetadataBudget(t *testing.T) {
	u := rawUnit("private-unit-id", "statement")
	u.Sources[0].PartSHA256 = "diagnostic-hash-not-for-answerer"
	u.Derived = &Metadata{Basis: "inferred", RecordKind: "fact", Subject: "subject", Attribution: "speaker", Scope: "scope", Flags: []string{"inference_source_count_violation"}}
	out, err := Pack([]Unit{u}, []float64{1}, MaxMemoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"subject":"subject"`, `"valid_from":null`, `"sources":[`, `"flags":["inference_source_count_violation"]`} {
		if !bytes.Contains(out.Payload, []byte(want)) {
			t.Fatalf("missing field %s", want)
		}
	}
	for _, absent := range []string{u.ID, "part_sha256", "diagnostic-hash", `"quote"`, `"arm"`, `"attempt_id"`} {
		if bytes.Contains(out.Payload, []byte(absent)) {
			t.Fatalf("leaked field %s", absent)
		}
	}
	short, err := Pack([]Unit{u}, []float64{1}, len(out.Payload)-1)
	if err != nil || len(short.OversizedIDs) != 1 || string(short.Payload) != `{"memory":[]}` {
		t.Fatal("metadata omitted from unit size")
	}
}

func TestPackRejectsMalformedInputs(t *testing.T) {
	u := rawUnit("a", "x")
	for name, check := range map[string]func() error{
		"nan":       func() error { _, e := Pack([]Unit{u}, []float64{math.NaN()}, MaxMemoryBytes); return e },
		"infinity":  func() error { _, e := Pack([]Unit{u}, []float64{math.Inf(1)}, MaxMemoryBytes); return e },
		"duplicate": func() error { _, e := Pack([]Unit{u, u}, []float64{1, 2}, MaxMemoryBytes); return e },
		"count":     func() error { _, e := Pack([]Unit{u}, nil, MaxMemoryBytes); return e },
		"utf8": func() error {
			bad := u
			bad.Text = string([]byte{0xff})
			_, e := Pack([]Unit{bad}, []float64{1}, MaxMemoryBytes)
			return e
		},
		"missing_refs": func() error {
			bad := u
			bad.Sources = nil
			_, e := Pack([]Unit{bad}, []float64{1}, MaxMemoryBytes)
			return e
		},
		"cap":          func() error { _, e := Pack(make([]Unit, 51), make([]float64, 51), MaxMemoryBytes); return e },
		"budget":       func() error { _, e := Pack(nil, nil, MaxMemoryBytes+1); return e },
		"empty_budget": func() error { _, e := Pack(nil, nil, 2); return e },
	} {
		t.Run(name, func(t *testing.T) {
			if check() == nil {
				t.Fatal("accepted")
			}
		})
	}
	out, err := Pack(nil, nil, MaxMemoryBytes)
	if err != nil || string(out.Payload) != `{"memory":[]}` {
		t.Fatal("empty payload invalid")
	}
}
