package eval

import (
	"context"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestSupportRequiresReturnedBytesNotOnlyEventIdentity(t *testing.T) {
	want := model.SpanRef{EventID: "same", Revision: 2, PartIndex: 1, Start: 2200, End: 2350}
	span := func(start, end int) model.SpanRef { s := want; s.Start = start; s.End = end; return s }
	old := span(2200, 2350)
	old.Revision = 1
	otherPart := span(2200, 2350)
	otherPart.PartIndex = 0
	for _, tc := range []struct {
		name    string
		spans   []model.SpanRef
		covered bool
	}{
		{"wrong_window", []model.SpanRef{span(0, 1024)}, false},
		{"gap", []model.SpanRef{span(2150, 2250), span(2260, 2400)}, false},
		{"old_revision", []model.SpanRef{old}, false},
		{"other_part", []model.SpanRef{otherPart}, false},
		{"joined_overlap", []model.SpanRef{span(2250, 2400), span(2100, 2280)}, true},
		{"full", []model.SpanRef{span(2100, 2400)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if coversSpan(want, tc.spans) != tc.covered {
				t.Fatal("wrong exact support coverage")
			}
		})
	}
}

func TestSharedRetrievalRefusesMissingOrIncorrectSpanGold(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	c := s.Cases[0]
	c.Supports[0][0].Span.Text = strings.Repeat("x", len(c.Supports[0][0].Span.Text))
	s.Cases = []Case{c}
	r := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB1})
	if !r.Failed() || r.Cases[0].ErrorCode != "gold_span_mismatch" || r.Cases[0].Metrics.Hit != nil {
		t.Fatal("wrong span gold became measured miss", r.Cases)
	}
	s.Cases[0].Supports[0][0].Span = nil
	r = RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB1})
	if !r.Failed() || r.Cases[0].ErrorCode != "exact_support_spans_required" {
		t.Fatal(r.Cases)
	}
}
