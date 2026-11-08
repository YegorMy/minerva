package longmemeval

import "fmt"

func checkIDs(name string, ids []string, want int, seen map[string]bool) error {
	if len(ids) != want {
		return fmt.Errorf("%s has %d ids, want %d", name, len(ids), want)
	}
	for _, id := range ids {
		if id == "" {
			return fmt.Errorf("%s has an empty id", name)
		}
		if seen[id] {
			return fmt.Errorf("%s has a duplicate id or overlaps another list", name)
		}
		seen[id] = true
	}
	return nil
}

// validatePlan rejects wrong sizes, empty ids, duplicates inside a list and pilot/dev overlap.
func validatePlan(p SamplePlan) error {
	seen := map[string]bool{}
	if err := checkIDs("pilot", p.PilotIDs, PilotAnswerable+PilotAbstention, seen); err != nil {
		return err
	}
	return checkIDs("dev", p.DevIDs, DevQuestions, seen)
}
