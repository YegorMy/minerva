package report_test

import (
	"github.com/YegorMy/minerva/experiments/g3/store"
	"math"
	"testing"
)

func TestDuplicateCellMustNotFlipWinner(t *testing.T) {
	f := newFx(t, 3)
	f.snap.Stage = f.stages(100, 150, i64(0), i64(0))
	good := f.must(t)
	if good.Selection.Winner == nil || *good.Selection.Winner != cHybT {
		t.Fatalf("control: %+v", good.Selection)
	}
	f.snap.Stage[0].Cells = []store.CellKey{cMemT, cHybT, cHybT}
	r, err := f.compare(t)
	if err == nil {
		t.Fatalf("duplicate cell accepted; Terra cost=%d, Luna cost=%d, winner=%+v", cellRow(t, r, cHybT).FullCostKnownPico, cellRow(t, r, cHybL).FullCostKnownPico, r.Selection.Winner)
	}
}

func TestStageLatencySumMustNotWrap(t *testing.T) {
	f := newFx(t, 3)
	f.snap.Stage = f.stages(0, 0, i64(math.MaxInt64), i64(0))
	r, err := f.compare(t)
	if err == nil {
		t.Fatalf("overflowing latency accepted: Terra latency=%d, winner=%+v reason=%s", *cellRow(t, r, cHybT).LatencyMS, r.Selection.Winner, r.Selection.Reason)
	}
}
