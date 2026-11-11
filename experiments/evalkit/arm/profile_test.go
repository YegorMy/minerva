package arm_test

import (
	"testing"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armtest"
)

func TestEmptyProfileRejectedBeforeAnyEffect(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	ex := arm.NewExecutor(arm.ExecConfig{Journal: w.Journal, Admission: w.Adm, Model: w.Model, Tools: w.Tools,
		SpecDigest: "d", ParseCitations: armtest.ParseCited})
	if _, err := ex.Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input()); err == nil {
		t.Fatal("empty ProfileID accepted")
	}
	if js, _ := w.Journal.Load(ctx, taskFor(s)); js.Config != nil || len(js.Steps) != 0 || len(w.Tools.Dispatched) != 0 {
		t.Error("effects ran before the config check")
	}
}
