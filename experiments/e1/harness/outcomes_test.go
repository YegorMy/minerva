package harness

import "testing"

func TestOutcomesKeepDenominatorAndReplicates(t *testing.T) {
	schedule := []CaseKey{{"one", "A", "main"}, {"two", "A", "main"}, {"three", "A", "main"}, {"one", "A", "repeat-1"}, {"two", "A", "repeat-1"}}
	yes := true
	rows := []Outcome{{schedule[0], "scored", &yes}, {schedule[1], "error", nil}, {schedule[3], "needs_review", nil}, {schedule[4], "error", nil}}
	report, err := CompleteOutcomes(schedule, rows)
	if err != nil || len(report.Rows) != 5 || len(report.Groups) != 2 {
		t.Fatalf("report: %v %+v", err, report)
	}
	main, repeat := report.Groups[0], report.Groups[1]
	if main.Total != 3 || main.Unrun != 1 || main.Errors != 1 || main.Accuracy != nil || main.LowerBound == nil || *main.LowerBound != 1.0/3 {
		t.Fatalf("incomplete result was promoted: %+v", main)
	}
	if repeat.Complete || repeat.Accuracy != nil || repeat.LowerBound != nil || repeat.NeedsReview != 1 {
		t.Fatalf("repeat substituted: %+v", repeat)
	}
	rows = append(rows, Outcome{schedule[2], "error", nil})
	report, err = CompleteOutcomes(schedule, rows)
	if err != nil || !report.Groups[0].Complete || *report.Groups[0].Accuracy != 1.0/3 {
		t.Fatal("failed row removed from denominator")
	}
}

func TestOutcomesRejectAmbiguousResults(t *testing.T) {
	key := CaseKey{"one", "B", "main"}
	yes := true
	for name, rows := range map[string][]Outcome{
		"duplicate":      {{key, "error", nil}, {key, "scored", &yes}},
		"unknown":        {{CaseKey{"two", "B", "main"}, "error", nil}},
		"unscored":       {{key, "scored", nil}},
		"error_correct":  {{key, "error", &yes}},
		"unknown_status": {{key, "ok", &yes}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := CompleteOutcomes([]CaseKey{key}, rows); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := CompleteOutcomes([]CaseKey{key, key}, nil); err == nil {
		t.Fatal("duplicate schedule accepted")
	}
	if _, err := CompleteOutcomes(nil, nil); err == nil {
		t.Fatal("empty suite reported success")
	}
}
