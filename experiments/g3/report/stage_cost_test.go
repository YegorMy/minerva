package report_test

import (
	"github.com/YegorMy/minerva/experiments/g3/report"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"testing"
)

func TestMissingFullStageCostCannotChooseWinner(t *testing.T) {
	f := newFx(t, 3)
	// Only Terra extraction is supplied; neither arm has index/retrieval measurements.
	f.snap.Stage = []report.StageCost{{ID: "ext-terra", Stage: "extraction", Cells: []store.CellKey{cHybT}, KnownPico: 500, LatencyMS: i64(100), InputSHA: h("artifact")}}
	r := f.must(t)
	if r.Selection.Winner != nil || !cellRow(t, r, cHybL).CostUnknown {
		t.Fatalf("incomplete measurements treated as full known cost: selection=%+v luna=%+v", r.Selection, cellRow(t, r, cHybL))
	}
}
func TestForeignCalibrationSampleCannotCalibrateReport(t *testing.T) {
	f := newFx(t, 3)
	f.setJudge(cHybL, 0, "no")
	f.jp.O2.SampleID = h("current sample")
	f.snap.Calibration.SampleID = h("previous run sample")
	r, err := f.compare(t)
	if err == nil && r.Selection.Calibrated {
		t.Fatalf("foreign sample passed gate: %+v", r.Selection)
	}
}
func TestStageCostValidation(t *testing.T) {
	for _, tc := range []string{"negative", "duplicate", "missing binding"} {
		t.Run(tc, func(t *testing.T) {
			f := newFx(t, 3)
			s := report.StageCost{ID: "ext-terra", Stage: "extraction", Cells: []store.CellKey{cHybT}, KnownPico: 100, LatencyMS: i64(100), InputSHA: h("artifact")}
			switch tc {
			case "negative":
				s.KnownPico = -100
			case "missing binding":
				s.InputSHA = ""
			}
			f.snap.Stage = []report.StageCost{s}
			if tc == "duplicate" {
				f.snap.Stage = append(f.snap.Stage, s)
			}
			if _, err := f.compare(t); err == nil {
				t.Fatalf("%s stage input accepted", tc)
			}
		})
	}
}
