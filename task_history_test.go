package minerva_test

import (
	"errors"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func TestAgentTaskSourceReceiptReplaysAcrossTurns(t *testing.T) {
	ctx := t.Context()
	s, err := minerva.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.WriteOwnerContext(ctx, owner, model.ContextWrite{SpaceID: "owner", Action: "create", Name: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	r := model.AgentNoteWrite{Action: "create", SpaceID: "owner", ContextID: p.ID, SessionID: "fixture", RequestID: "task",
		RecordKind: model.RecordPlan, Assignee: "owner", Statement: "Check the invoice"}
	if _, err := s.WriteAgentNote(ctx, owner, r); !errors.Is(err, model.ErrTaskSourceRequired) {
		t.Fatal(err)
	}
	r.TransitionSource = &model.TaskSourceChoice{Kind: model.TaskSourceOwnerTurn, Quote: "Check the invoice"}
	if _, err := s.WriteAgentNote(ctx, owner, r); !errors.Is(err, model.ErrTaskTurnUnavailable) {
		t.Fatal(err)
	}
	r.Decision = &model.TaskDecisionLocation{Conversation: model.TaskConversationKey{
		SpaceID: "owner", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:sample"}, TurnID: "t1"}
	if _, err := s.WriteAgentNote(ctx, owner, r); !errors.Is(err, model.ErrTaskOwnerMessageAbsent) {
		t.Fatal(err)
	}
	r.OwnerEventID = "e000003"
	receipt, err := s.WriteAgentNote(ctx, owner, r)
	if err != nil || receipt.Transition == nil || receipt.Transition.SourceState != model.TaskSourcePending || receipt.Transition.Number != 1 {
		t.Fatal(receipt, err)
	}
	r.Decision, r.OwnerEventID = nil, ""
	got, err := s.ReplayAgentNote(ctx, owner, r)
	if err != nil || got == nil || !got.Replayed || got.Ref != receipt.Ref || *got.Transition != *receipt.Transition {
		t.Fatal(got, err)
	}
	r.TransitionSource.Quote = "Find the invoice"
	if _, err := s.ReplayAgentNote(ctx, owner, r); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
	page, err := s.TaskHistory(ctx, owner, model.TaskHistoryRequest{SpaceID: r.SpaceID, TaskID: receipt.Ref.ID})
	if err != nil || page.TransitionCount != 1 || page.Transitions[0].Decision.TurnID != "t1" ||
		page.Transitions[0].Source.Journal.EventExternalID != "e000003" ||
		page.Transitions[0].Source.Quote != "Check the invoice" {
		t.Fatal(page, err)
	}
}
