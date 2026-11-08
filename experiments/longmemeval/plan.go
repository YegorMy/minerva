package longmemeval

import "fmt"

func validatePlan(p SamplePlan) error {
	if len(p.PilotIDs) != PilotAnswerable+PilotAbstention {
		return fmt.Errorf("pilot has %d ids, want %d", len(p.PilotIDs), PilotAnswerable+PilotAbstention)
	}
	if len(p.DevIDs) != DevQuestions {
		return fmt.Errorf("dev has %d ids, want %d", len(p.DevIDs), DevQuestions)
	}
	in := make(map[string]bool, len(p.PilotIDs))
	for _, id := range p.PilotIDs {
		if in[id] {
			return fmt.Errorf("duplicate pilot id")
		}
		in[id] = true
	}
	for _, id := range p.DevIDs {
		if in[id] {
			return fmt.Errorf("dev id overlaps pilot")
		}
	}
	return nil
}
