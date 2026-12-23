package answer_test

import (
	"fmt"
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/store"
)

// The eval schedule is the owner's: the five cells (745 tasks for 149 questions), or, if the budget
// forces it, raw plus the two hybrid cells (447). Found while writing the eval slice: CheckSchedule
// and plan sealing accepted only raw plus the memory and hybrid cell of ONE extractor.

func schedule(split string, cells []store.CellKey, n int) answer.AnswerPlan {
	p := answer.AnswerPlan{Suite: question.SuitePin{Split: split, Denominator: n}}
	for _, c := range cells {
		for i := 0; i < n; i++ {
			p.Tasks = append(p.Tasks, answer.PlanTask{TaskID: answer.TaskIDFor(answer.CellName(c), fmt.Sprintf("q%03d", i+1)), Cell: c, Question: question.OpaqueID(fmt.Sprintf("q%03d", i+1))})
		}
	}
	return p
}

func TestCheckScheduleAcceptsTheFiveEvalCellsAndRawPlusBothHybrids(t *testing.T) {
	raw := store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
	ht := store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}
	hl := store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtLuna}
	mt := store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtTerra}
	ml := store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtLuna}
	if p := schedule("eval", store.CalCells(), 149); p.CheckSchedule() != nil || len(p.Tasks) != 745 {
		t.Errorf("five eval cells (745 tasks): %v", p.CheckSchedule())
	}
	if p := schedule("eval", []store.CellKey{raw, ht, hl}, 149); p.CheckSchedule() != nil || len(p.Tasks) != 447 {
		t.Errorf("raw + both hybrids (447 tasks): %v", p.CheckSchedule())
	}
	for name, cells := range map[string][]store.CellKey{
		"raw only": {raw}, "both hybrids without raw": {ht, hl}, "four cells": {raw, ht, hl, mt}, "raw + the two memory cells": {raw, mt, ml},
	} {
		if p := schedule("eval", cells, 149); p.CheckSchedule() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if p := schedule("cal", []store.CellKey{raw, ht, hl}, 47); p.CheckSchedule() == nil {
		t.Error("cal accepted a three-cell schedule")
	}
	if p := schedule("cal", store.CalCells(), 47); p.CheckSchedule() != nil {
		t.Errorf("cal five cells: %v", p.CheckSchedule())
	}
}
