package harness

// CaseKey identifies an explicit entry in the frozen evaluation schedule. The
// caller supplies main/repeat rows; this package never invents a C replicate or
// substitutes a successful retry for another scheduled replicate.
type CaseKey struct {
	CaseID      string `json:"case_id"`
	Arm         string `json:"arm"`
	ReplicateID string `json:"replicate_id"`
}

type Outcome struct {
	CaseKey
	Status  string `json:"status"` // scored|error|needs_review|unrun
	Correct *bool  `json:"correct"`
}

type GroupSummary struct {
	Arm         string   `json:"arm"`
	ReplicateID string   `json:"replicate_id"`
	Total       int      `json:"total"`
	Scored      int      `json:"scored"`
	Errors      int      `json:"errors"`
	NeedsReview int      `json:"needs_review"`
	Unrun       int      `json:"unrun"`
	Correct     int      `json:"correct"`
	Complete    bool     `json:"complete"`
	Accuracy    *float64 `json:"accuracy"`
	LowerBound  *float64 `json:"correct_over_all_cases_lower_bound"`
}

type OutcomesReport struct {
	Rows   []Outcome      `json:"rows"`
	Groups []GroupSummary `json:"groups"`
}

// CompleteOutcomes retains every frozen row, adding unrun for missing results.
// Unknown/duplicate rows are errors. Only an explicit score carries correctness;
// execution errors count as unsuccessful, pending review is not a score. It does
// not assess semantics or infer abstention quality from an empty retrieval result.
func CompleteOutcomes(schedule []CaseKey, rows []Outcome) (OutcomesReport, error) {
	var out OutcomesReport
	if len(schedule) == 0 {
		return out, invalid()
	}
	wanted := make(map[CaseKey]bool, len(schedule))
	for _, key := range schedule {
		if key.CaseID == "" || key.ReplicateID == "" ||
			(key.Arm != "A" && key.Arm != "B" && key.Arm != "C") || wanted[key] {
			return out, invalid()
		}
		wanted[key] = true
	}
	actual := make(map[CaseKey]Outcome, len(rows))
	for _, row := range rows {
		if _, duplicate := actual[row.CaseKey]; duplicate || !wanted[row.CaseKey] {
			return out, invalid()
		}
		switch row.Status {
		case "scored":
			if row.Correct == nil {
				return out, invalid()
			}
		case "error", "needs_review", "unrun":
			if row.Correct != nil {
				return out, invalid()
			}
		default:
			return out, invalid()
		}
		actual[row.CaseKey] = row
	}
	groups := make(map[[2]string]int)
	for _, key := range schedule {
		row, ok := actual[key]
		if !ok {
			row = Outcome{CaseKey: key, Status: "unrun"}
		}
		out.Rows = append(out.Rows, row)
		groupKey := [2]string{key.Arm, key.ReplicateID}
		i, ok := groups[groupKey]
		if !ok {
			i = len(out.Groups)
			groups[groupKey] = i
			out.Groups = append(out.Groups, GroupSummary{Arm: key.Arm, ReplicateID: key.ReplicateID})
		}
		g := &out.Groups[i]
		g.Total++
		switch row.Status {
		case "scored":
			g.Scored++
			if *row.Correct {
				g.Correct++
			}
		case "error":
			g.Errors++
		case "needs_review":
			g.NeedsReview++
		case "unrun":
			g.Unrun++
		}
	}
	for i := range out.Groups {
		g := &out.Groups[i]
		g.Complete = g.Unrun == 0 && g.NeedsReview == 0
		rate := float64(g.Correct) / float64(g.Total)
		if g.Complete {
			g.Accuracy = &rate
		}
		if g.Scored > 0 {
			g.LowerBound = &rate
		}
	}
	return out, nil
}
