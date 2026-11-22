package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"aluna/minerva"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func TestMCPConversationTaskHistoryAndSourceCorrection(t *testing.T) {
	gate := policy.GateFunc(func(_ context.Context, req policy.Request) error {
		if req.Operation == policy.MemoryHistory && req.ObjectID == "" &&
			(req.Auth.Principal != "agent:aluna" || req.Auth.Writable || req.Auth.Owner) {
			return model.ErrDenied
		}
		return nil
	})
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(gate))
	first := f.task(f.project("Release"), "create")
	first.Assignee = "self"
	owner := mcpOwner{data: f.env.data, timeout: 3 * time.Second, agent: "aluna"}
	client := testNoteClient(t, owner, "personal")
	f.client = client
	var created, closed model.BeliefReceipt
	f.call("memory_note", first, &created)
	f.call("memory_note", model.AgentNoteWrite{
		SpaceID: "personal", ContextID: first.ContextID, Action: "complete", ID: created.Ref.ID,
		SessionID: "fixture", RequestID: "complete", ExpectedRevision: created.Ref.Revision, Reason: "Release completed",
		TransitionSource: first.TransitionSource,
	}, &closed)
	var evidence model.SearchPage
	f.call("source_search", map[string]string{"text": "погоду"}, &evidence)
	if len(evidence.Results) != 1 {
		t.Fatal(evidence)
	}
	hit := evidence.Results[0]
	query := model.ConversationTaskHistoryRequest{
		SpaceID: "personal", ConversationID: hit.ConversationID, Relation: model.TaskBasedOn, Limit: 1,
	}
	var page model.ConversationTaskHistoryPage
	f.call("conversation_task_history", query, &page)
	if page.Total != 2 || len(page.Transitions) != 1 || page.Transitions[0].Ref != closed.Ref || page.NextBefore == nil ||
		!slices.Equal(page.Transitions[0].Relations, []string{model.TaskBasedOn}) {
		t.Fatal(page)
	}
	step := page.Transitions[0]
	query.Before = page.NextBefore
	f.call("conversation_task_history", query, &page)
	if page.Total != 2 || len(page.Transitions) != 1 || page.Transitions[0].Ref != created.Ref || page.NextBefore != nil {
		t.Fatal(page)
	}

	correction := model.TaskSourceCorrectionRequest{
		SpaceID: "personal", TaskID: closed.Ref.ID, Number: step.Number, ExpectedSourceVersion: step.SourceVersion,
		Source: model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: &hit.Ref}, SessionID: "fixture", RequestID: "correct",
	}
	if _, err := owner.call(t.Context(), "task.source.correct", correction); err == nil || err.Error() != "invalid" {
		t.Fatalf("correction on read route: %v", err)
	}
	f.client = namedNoteClient(t, f.env, "codex")
	for tool, request := range map[string]any{"conversation_task_history": query, "task_transition_source_correct": correction} {
		if got := f.call(tool, request, nil); got != "denied" {
			t.Fatalf("%s as a different agent: %s", tool, got)
		}
	}
	f.client = client
	var corrected model.TaskTransition
	for range 2 { // Replaying a correction must succeed with the original source version.
		f.call("task_transition_source_correct", correction, &corrected)
		if corrected.Ref != closed.Ref || corrected.Number != step.Number || corrected.TaskStatus != model.TaskCompleted ||
			corrected.SourceVersion != step.SourceVersion+1 || corrected.Source == nil || corrected.Source.Ref == nil || *corrected.Source.Ref != hit.Ref {
			t.Fatal(corrected)
		}
	}
	stale := correction
	stale.RequestID = "stale"
	if got := f.call("task_transition_source_correct", stale, nil); got != "conflict" {
		t.Fatal(got)
	}
	var history model.TaskHistoryPage
	f.call("task_history", map[string]string{"task_id": closed.Ref.ID}, &history)
	if history.Task != closed.Ref || history.TaskStatus != model.TaskCompleted || history.TransitionCount != 2 || len(history.Transitions) != 2 {
		t.Fatal(history)
	}
	prior := history.Transitions[0].SourceCorrections
	if len(prior) != 1 || prior[0].Author != "agent:aluna" || prior[0].PreviousSourceVersion != step.SourceVersion ||
		prior[0].PreviousSource == nil || prior[0].PreviousSource.Ref == nil || *prior[0].PreviousSource.Ref != *first.TransitionSource.Ref {
		t.Fatal(prior)
	}
}
