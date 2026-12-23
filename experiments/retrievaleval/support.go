package eval

import (
	"context"
	"errors"
	"sort"

	"github.com/YegorMy/minerva/model"
)

func exactSupportCovered(ctx context.Context, e *environment, ref model.EventRef, gold *SupportSpan, page searchPage) (bool, bool, error) {
	want := model.SpanRef{EventID: ref.EventID, Revision: ref.Revision, PartIndex: gold.Part, Start: gold.Start, End: gold.End}
	quote, err := e.service.OpenSpan(ctx, owner, want)
	if err != nil || quote.Text != gold.Text {
		return false, false, errors.New("gold_span_mismatch")
	}
	if page.Evidence == nil {
		// B0 emits whole source events. The caller also checks event/revision.
		return true, false, nil
	}
	var spans []model.SpanRef
	for _, h := range page.Evidence.Hits {
		spans = append(spans, h.Spans...)
	}
	n := coveredBytes(want, spans)
	return n == want.End-want.Start, n > 0 && n < want.End-want.Start, nil
}

// Coverage is the union of actual emitted ranges in one exact source revision.
// Two overlapping windows do not become two independent supporting facts.
func coversSpan(want model.SpanRef, got []model.SpanRef) bool {
	return coveredBytes(want, got) == want.End-want.Start
}

func coveredBytes(want model.SpanRef, got []model.SpanRef) int {
	var intervals []model.SpanRef
	for _, s := range got {
		if s.EventID == want.EventID && s.Revision == want.Revision && s.PartIndex == want.PartIndex {
			intervals = append(intervals, s)
		}
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i].Start < intervals[j].Start })
	end, total := want.Start, 0
	for _, s := range intervals {
		a, b := max(want.Start, s.Start), min(want.End, s.End)
		if b > max(a, end) {
			total += b - max(a, end)
		}
		if b > end {
			end = b
		}
	}
	return total
}
