package model

import "testing"

func TestContextTaskFields(t *testing.T) {
	base := BeliefWrite{HomeContexts: []string{"context"}, Evidence: []EvidenceRef{{Span: &SpanRef{}}}, Status: StatusActive}
	for _, c := range []struct {
		kind, status, assignee, due, reason string
		ok                                  bool
	}{
		{RecordPlan, StatusActive, "agent", "2028-02-29", "", true},
		{RecordCommitment, StatusActive, "other:Ирина", "", "", true},
		{RecordPlan, StatusActive, "", "", "", false},
		{RecordPlan, StatusActive, "other: ", "", "", false},
		{RecordPlan, StatusActive, "owner", "2026-02-29", "", false},
		{RecordDecision, StatusActive, "", "2026-01-02", "", false},
		{RecordDecision, StatusActive, "", "", "", true},
		{RecordCommitment, StatusArchived, "owner", "", "Cancelled by owner", true},
		{RecordPlan, StatusCompleted, "owner", "", "", false},
	} {
		w := base
		w.RecordKind, w.Status, w.Reason = c.kind, c.status, c.reason
		n := NoteDetails{Assignee: c.assignee, Due: c.due}
		if err := n.validate(w); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}
