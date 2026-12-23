package segment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

// The expected windows in testdata/golden_windows.json were produced ONCE by the
// experiments/e1/segment (segmentation/1) implementation over the fixtures below. This test
// never imports experiments: it pins the port to those recorded results.

type goldenEvent struct {
	Alias   string `json:"alias"`
	PartPos int    `json:"part_pos"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Sliced  bool   `json:"sliced"`
}

type goldenSegment struct {
	ID         string        `json:"id"`
	WireSHA256 string        `json:"wire_sha256"`
	WireBytes  int           `json:"wire_bytes"`
	Events     []goldenEvent `json:"events"`
}

type goldenOutcome struct {
	Name     string          `json:"name"`
	Status   string          `json:"status"`
	Error    string          `json:"error,omitempty"`
	Segments []goldenSegment `json:"segments,omitempty"`
}

type goldenFile struct {
	SpecVersion string          `json:"spec_version"`
	SpecSHA256  string          `json:"spec_sha256"`
	Outcomes    []goldenOutcome `json:"outcomes"`
}

type goldenCase struct {
	name  string
	parts []Part
	limit int
}

func gpart(ev string, rev int64, i int, role, text string) Part {
	tm := "2026-03-02T10:15:00Z"
	sp := "Alice"
	p := Part{EventID: ev, Revision: rev, PartIndex: i, Role: role, Time: &tm, Text: []byte(text)}
	if role == "user" {
		p.Speaker = &sp
	}
	return p
}

func goldenCases() []goldenCase {
	esc := "quote \" backslash \\ <tag> & \u2028 \n\t\x00\x1f end"
	return []goldenCase{
		{"empty context", nil, 1000},
		{"one short part", []Part{gpart("e1", 1, 0, "user", "hello")}, 16384},
		{"several parts one segment", []Part{gpart("e1", 1, 0, "user", "a"), gpart("e2", 1, 0, "assistant", "b"), gpart("e3", 2, 1, "user", "c")}, 16384},
		{"parts overflow into segments", []Part{
			gpart("e1", 1, 0, "user", strings.Repeat("a", 300)), gpart("e2", 1, 0, "assistant", strings.Repeat("b", 300)),
			gpart("e3", 1, 0, "user", strings.Repeat("c", 300)), gpart("e4", 1, 0, "assistant", "tail")}, 700},
		{"oversized part sliced, tail joins last slice", []Part{
			gpart("a", 1, 0, "user", "short"), gpart("b", 1, 2, "assistant", strings.Repeat("abcdefghij", 300)), gpart("c", 1, 0, "user", "tail")}, 600},
		{"escaped characters are measured", []Part{gpart("e1", 1, 0, "user", esc), gpart("e2", 1, 0, "assistant", strings.Repeat(esc, 20))}, 700},
		{"unicode slice boundaries", []Part{gpart("e1", 1, 0, "assistant", strings.Repeat("a\U0001F600b", 200)), gpart("e2", 1, 0, "user", strings.Repeat("世é", 150))}, 333},
		{"one rune does not fit", []Part{gpart("e1", 1, 0, "user", strings.Repeat("\U0001F600", 10))}, 150},
		{"invalid part: empty text", []Part{gpart("e1", 1, 0, "user", "")}, 1000},
	}
}

func outcomeOf(c goldenCase) goldenOutcome {
	out := goldenOutcome{Name: c.name}
	r, err := Build("ctx1", c.parts, c.limit)
	if err != nil {
		out.Status = "error"
		out.Error = "error"
		if errors.Is(err, ErrTooSmall) {
			out.Error = "too_small"
		}
		return out
	}
	out.Status = r.Status
	for _, s := range r.Segments {
		sum := sha256.Sum256(s.Wire)
		gs := goldenSegment{ID: s.ID, WireSHA256: hex.EncodeToString(sum[:]), WireBytes: len(s.Wire)}
		for _, e := range s.Events {
			gs.Events = append(gs.Events, goldenEvent{e.Alias, e.PartPos, e.Start, e.End, e.Sliced})
		}
		out.Segments = append(out.Segments, gs)
	}
	return out
}

func TestWindowsEqualExperimentsVersion(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden_windows.json")
	if err != nil {
		t.Fatal(err)
	}
	var want goldenFile
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if want.SpecVersion != SpecVersion || want.SpecSHA256 != SpecSHA256() {
		t.Fatalf("spec identity differs from the experiments version: %s %s", want.SpecVersion, want.SpecSHA256)
	}
	cases := goldenCases()
	if len(cases) != len(want.Outcomes) {
		t.Fatalf("%d cases, %d recorded outcomes", len(cases), len(want.Outcomes))
	}
	sawSlice, sawMulti := false, false
	for i, c := range cases {
		got, exp := outcomeOf(c), want.Outcomes[i]
		gb, _ := json.Marshal(got)
		eb, _ := json.Marshal(exp)
		if string(gb) != string(eb) {
			t.Errorf("%s:\n got %s\nwant %s", c.name, gb, eb)
		}
		sawMulti = sawMulti || len(got.Segments) > 1
		for _, s := range got.Segments {
			for _, e := range s.Events {
				sawSlice = sawSlice || e.Sliced
			}
		}
	}
	if !sawSlice || !sawMulti {
		t.Fatal("fixtures must exercise slicing and several segments")
	}
}

func TestPortConstants(t *testing.T) {
	if WireFormat != model.WireFormatVersion {
		t.Fatalf("wire format %q differs from the model constant", WireFormat)
	}
	if SpecVersion != "segmentation/1" || DefaultSegmentBytes != 16384 {
		t.Fatal("port constants")
	}
}
