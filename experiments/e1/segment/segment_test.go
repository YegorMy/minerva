package segment

import (
	"bytes"
	"errors"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
)

func part(ev string, i int, role, text string) Part {
	t := "2026-03-02T10:15:00Z"
	return Part{EventID: ev, Revision: 1, PartIndex: i, Role: role, Time: &t, Text: []byte(text)}
}

func mustBuild(t *testing.T, parts []Part, limit int) Result {
	t.Helper()
	r, err := Build("ctx1", parts, limit)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Segments {
		if len(s.Wire) > limit {
			t.Fatalf("segment %s is %d bytes, limit %d", s.ID, len(s.Wire), limit)
		}
	}
	return r
}

func TestSpecHashStable(t *testing.T) {
	if SpecVersion != "segmentation/1" || len(SpecSHA256()) != 64 || SpecSHA256() != SpecSHA256() {
		t.Fatal("spec identity")
	}
}

func TestEscapedJSONCharsAreMeasured(t *testing.T) {
	text := "quote \" backslash \\ <tag> & \n\t\x00\x1f    end"
	parts := []Part{part("e1", 0, "user", text), part("e2", 0, "assistant", strings.Repeat(text, 20))}
	r := mustBuild(t, parts, 700)
	if len(r.Segments) < 2 {
		t.Fatalf("expected several segments, got %d", len(r.Segments))
	}
	var got bytes.Buffer
	for _, s := range r.Segments {
		var w artifact.WireConversation
		if err := artifact.DecodeStrict(s.Wire, &w); err != nil {
			t.Fatal(err)
		}
		for _, e := range w.Events {
			if strings.HasPrefix(e.EventID, "e2#") {
				got.WriteString(e.Text)
			}
		}
	}
	if got.String() != strings.Repeat(text, 20) {
		t.Fatal("escaped text does not round-trip through slices")
	}
}

func TestUnicodeBoundaries(t *testing.T) {
	for _, r := range []string{"\U0001D11E", "世", "é", "a\U0001F600b"} {
		text := strings.Repeat(r, 400)
		for limit := 200; limit < 240; limit++ {
			res, err := Build("ctx1", []Part{part("e1", 0, "assistant", text)}, limit)
			if err != nil {
				t.Fatalf("limit %d: %v", limit, err)
			}
			for _, s := range res.Segments {
				for _, e := range s.Events {
					sl := []byte(text)[e.Start:e.End]
					if !utf8.Valid(sl) || !utf8.RuneStart([]byte(text)[e.Start]) {
						t.Fatalf("slice not on rune boundaries (limit %d)", limit)
					}
				}
			}
		}
	}
}

func TestSlicingAliasesAndWholeParts(t *testing.T) {
	big := strings.Repeat("abcdefghij", 300)
	parts := []Part{part("a", 0, "user", "short"), part("b", 2, "assistant", big), part("c", 0, "user", "tail")}
	r := mustBuild(t, parts, 600)
	var sliced, whole int
	seen := map[string]bool{}
	for _, s := range r.Segments {
		for _, e := range s.Events {
			if seen[e.Alias] {
				t.Fatal("duplicate alias across segments")
			}
			seen[e.Alias] = true
			if e.Sliced {
				sliced++
				if !strings.Contains(e.Alias, "b#1/2@") {
					t.Fatalf("slice alias %q", e.Alias)
				}
			} else {
				whole++
				if strings.Contains(e.Alias, "@") {
					t.Fatalf("whole alias %q", e.Alias)
				}
			}
		}
	}
	if sliced < 5 || whole != 2 {
		t.Fatalf("sliced %d whole %d", sliced, whole)
	}
	if r.Segments[0].ID != "ctx1/s01" {
		t.Fatalf("segment id %q", r.Segments[0].ID)
	}
	// "short" shares no segment with the slices of b (oversized part starts a new segment);
	// "tail" joins the segment of the last slice.
	last := r.Segments[len(r.Segments)-1]
	if !strings.HasPrefix(last.Events[len(last.Events)-1].Alias, "c#1/0") {
		t.Fatalf("tail did not join the last slice's segment: %v", last.Events)
	}
}

func TestOneRuneTooBigIsError(t *testing.T) {
	text := strings.Repeat("\U0001F600", 40)
	p := []Part{part("e1", 0, "user", text)}
	min := 0
	for l := 1; l < 400; l++ {
		if _, err := Build("ctx1", p, l); err == nil {
			min = l
			break
		} else if !errors.Is(err, ErrTooSmall) {
			t.Fatalf("limit %d: unexpected error %v", l, err)
		}
	}
	if min == 0 {
		t.Fatal("never succeeded")
	}
	if _, err := Build("ctx1", p, min-1); !errors.Is(err, ErrTooSmall) {
		t.Fatalf("limit %d: %v", min-1, err)
	}
	if _, err := Build("ctx1", p, 10); !errors.Is(err, ErrTooSmall) {
		t.Fatal("framing alone does not fit")
	}
}

func TestEmptyContextAndBadParts(t *testing.T) {
	r, err := Build("ctx1", nil, 1000)
	if err != nil || r.Status != StatusEmpty || len(r.Segments) != 0 {
		t.Fatalf("%v %+v", err, r)
	}
	if _, err := Build("ctx1", []Part{part("e", 0, "user", "")}, 1000); err == nil {
		t.Fatal("empty-text part accepted")
	}
	if _, err := Build("ctx1", []Part{{EventID: "e", Revision: 1, Role: "user", Text: []byte{0xff}}}, 1000); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
	if _, err := Build("", []Part{part("e", 0, "user", "x")}, 1000); err == nil {
		t.Fatal("empty context id accepted")
	}
}

func TestExactCoverageRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(20261108))
	alphabet := []string{"a", "b", " ", "\n", "\"", "\\", "<", "é", "世", "\U0001F600", " ", "\x00", "ё"}
	for iter := 0; iter < 300; iter++ {
		n := 1 + rng.Intn(8)
		var parts []Part
		for i := 0; i < n; i++ {
			var sb strings.Builder
			for k, m := 0, 1+rng.Intn(2500); k < m; k++ {
				sb.WriteString(alphabet[rng.Intn(len(alphabet))])
			}
			role := []string{"user", "assistant"}[rng.Intn(2)]
			parts = append(parts, part("ev"+string(rune('a'+i)), rng.Intn(3), role, sb.String()))
		}
		limit := 250 + rng.Intn(1500)
		res, err := Build("ctx1", parts, limit)
		if err != nil {
			t.Fatalf("iter %d: %v", iter, err)
		}
		// independent reconstruction
		rebuilt := make([]bytes.Buffer, n)
		for _, s := range res.Segments {
			if len(s.Wire) > limit {
				t.Fatalf("iter %d: %d > %d", iter, len(s.Wire), limit)
			}
			var w artifact.WireConversation
			if err := artifact.DecodeStrict(s.Wire, &w); err != nil {
				t.Fatal(err)
			}
			al := map[string]bool{}
			for i, e := range s.Events {
				if al[e.Alias] {
					t.Fatal("duplicate alias in segment")
				}
				al[e.Alias] = true
				rebuilt[e.PartPos].WriteString(w.Events[i].Text)
			}
		}
		for i, p := range parts {
			if rebuilt[i].String() != string(p.Text) {
				t.Fatalf("iter %d: part %d not covered exactly", iter, i)
			}
		}
	}
}

func TestDeterministic(t *testing.T) {
	parts := []Part{part("a", 0, "user", strings.Repeat("x\U0001F600", 3000)), part("b", 0, "assistant", "ok")}
	r1, r2 := mustBuild(t, parts, 1000), mustBuild(t, parts, 1000)
	if len(r1.Segments) != len(r2.Segments) {
		t.Fatal("segment count differs")
	}
	for i := range r1.Segments {
		if !bytes.Equal(r1.Segments[i].Wire, r2.Segments[i].Wire) || r1.Segments[i].ID != r2.Segments[i].ID {
			t.Fatal("not deterministic")
		}
	}
}

func TestVerifyDetectsGap(t *testing.T) {
	parts := []Part{part("a", 0, "user", strings.Repeat("abcdefghij", 200))}
	r := mustBuild(t, parts, 500)
	r.Segments[0].Events[0].End--
	if Verify("ctx1", parts, r) == nil {
		t.Fatal("gap not detected")
	}
}
