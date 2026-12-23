package report_test

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/report"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/experiments/g3/suite"
	"github.com/YegorMy/minerva/model"
)

func sp(ev string, rev int64, part, start, end int) model.SpanRef {
	return model.SpanRef{EventID: ev, Revision: rev, PartIndex: part, Start: start, End: end}
}

func gs(r model.SpanRef) suite.GoldSpan { return suite.GoldSpan{Ref: r} }

func pack(t *testing.T, raws []model.SpanRef, mems int) retrieve.PackedContext {
	t.Helper()
	var c retrieve.Candidates
	for i, r := range raws {
		c.Raw = append(c.Raw, retrieve.RawItem{Span: r, Text: "t" + string(rune('a'+i)), Role: "user"})
	}
	for i := 0; i < mems; i++ {
		c.Memory = append(c.Memory, retrieve.MemoryItem{Ref: model.MemoryRef{Kind: model.RefBelief, ID: "bel_" + string(rune('a'+i)), Revision: 1}, Text: "m", Status: "active"})
	}
	pc, err := retrieve.Pack(retrieve.DefaultH1(), c)
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

func gold(groups ...[]suite.GoldSpan) suite.Gold {
	return suite.Gold{ID: question.OpaqueID("q001"), Answerability: "answerable", SupportGroups: groups}
}

// G07: interval-union coverage, OR of AND groups. Never a semantic verdict.
func TestG07OrOfAndGroupsAndWideChunks(t *testing.T) {
	g := gold([]suite.GoldSpan{gs(sp("e1", 1, 0, 10, 30)), gs(sp("e2", 1, 0, 0, 20))}, []suite.GoldSpan{gs(sp("e3", 1, 0, 5, 15))})
	// a raw chunk wider than the gold quote covers it fully
	pc := pack(t, []model.SpanRef{sp("e3", 1, 0, 0, 200)}, 0)
	r := report.Coverage(g, pc, nil)
	if !r.Applicable || !r.CompleteGroup || r.BytesRequired != 20+20+10 || r.BytesCovered != 10 {
		t.Fatalf("%+v", r)
	}
	// only the first span of the AND group: bytes are covered, the group is not complete
	pc = pack(t, []model.SpanRef{sp("e1", 1, 0, 0, 100)}, 0)
	r = report.Coverage(g, pc, nil)
	if r.CompleteGroup || r.BytesCovered != 20 {
		t.Fatalf("%+v", r)
	}
	// both spans of the first group: complete through the other alternative
	pc = pack(t, []model.SpanRef{sp("e1", 1, 0, 0, 100), sp("e2", 1, 0, 0, 20)}, 0)
	if r = report.Coverage(g, pc, nil); !r.CompleteGroup || r.BytesCovered != 40 {
		t.Fatalf("%+v", r)
	}
}

func TestG07OverlapIsNotCountedTwiceAndWrongRevisionCoversNothing(t *testing.T) {
	g := gold([]suite.GoldSpan{gs(sp("e1", 1, 0, 0, 100))})
	pc := pack(t, []model.SpanRef{sp("e1", 1, 0, 0, 60), sp("e1", 1, 0, 40, 100)}, 0)
	if r := report.Coverage(g, pc, nil); r.BytesCovered != 100 || r.BytesRequired != 100 || !r.CompleteGroup {
		t.Fatalf("%+v", r)
	}
	pc = pack(t, []model.SpanRef{sp("e1", 1, 0, 0, 60), sp("e1", 1, 0, 0, 60), sp("e1", 1, 0, 30, 60)}, 0)
	if r := report.Coverage(g, pc, nil); r.BytesCovered != 60 || r.CompleteGroup {
		t.Fatalf("duplicate/overlap double counted: %+v", r)
	}
	for name, other := range map[string]model.SpanRef{"revision": sp("e1", 2, 0, 0, 100), "part": sp("e1", 1, 1, 0, 100), "event": sp("e9", 1, 0, 0, 100)} {
		pc = pack(t, []model.SpanRef{other}, 0)
		if r := report.Coverage(g, pc, nil); r.BytesCovered != 0 || r.CompleteGroup || !r.Applicable {
			t.Fatalf("%s covers: %+v", name, r)
		}
	}
}

func TestG07CitedRangesAreCountedSeparatelyFromDelivered(t *testing.T) {
	g := gold([]suite.GoldSpan{gs(sp("e1", 1, 0, 0, 50)), gs(sp("e2", 1, 0, 0, 50))})
	a, b := sp("e1", 1, 0, 0, 50), sp("e2", 1, 0, 0, 50)
	pc := pack(t, []model.SpanRef{a, b}, 1)
	mem := model.MemoryRef{Kind: model.RefBelief, ID: "bel_a", Revision: 1}
	r := report.Coverage(g, pc, []retrieve.CitationTarget{{Span: &a}, {Mem: &mem}})
	if !r.CompleteGroup || r.BytesCovered != 100 || r.CitedBytesCovered != 50 || r.CitedCompleteGroup {
		t.Fatalf("%+v", r)
	}
	// a cited range that was never delivered does not extend delivered coverage
	c := sp("e1", 1, 0, 0, 50)
	pc = pack(t, []model.SpanRef{b}, 0)
	r = report.Coverage(g, pc, []retrieve.CitationTarget{{Span: &c}})
	if r.BytesCovered != 50 {
		t.Fatalf("%+v", r)
	}
}

func TestG07MemoryOnlyAndEmptyGoldAreNotApplicable(t *testing.T) {
	g := gold([]suite.GoldSpan{gs(sp("e1", 1, 0, 0, 50))})
	pc := pack(t, nil, 2)
	mem := store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtTerra}
	if r := report.CoverageCell(mem, g, pc, nil); r.Applicable || r.BytesCovered != 0 {
		t.Fatalf("memory-only is not 0%%: %+v", r)
	}
	if r := report.Coverage(g, pc, nil); r.Applicable {
		t.Fatalf("a context without source items has no direct-source coverage: %+v", r)
	}
	hyb := store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}
	if r := report.CoverageCell(hyb, g, pack(t, []model.SpanRef{sp("e9", 1, 0, 0, 5)}, 0), nil); !r.Applicable || r.BytesCovered != 0 {
		t.Fatalf("a hybrid miss is a real zero: %+v", r)
	}
	empty := suite.Gold{ID: "q002", Answerability: "absent_no_support"}
	raw := store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
	if r := report.CoverageCell(raw, empty, pack(t, []model.SpanRef{sp("e1", 1, 0, 0, 5)}, 0), nil); r.Applicable || r.CompleteGroup {
		t.Fatalf("empty gold is not a vacuous 100%%: %+v", r)
	}
}
