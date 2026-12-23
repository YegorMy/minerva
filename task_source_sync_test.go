package minerva_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func TestAgentTaskSourceReconcilesIncrementalAlunaImport(t *testing.T) {
	ctx := t.Context()
	s, err := minerva.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	project, err := s.WriteOwnerContext(ctx, owner, model.ContextWrite{SpaceID: "owner", Action: "create", Name: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	worker := model.Auth{Principal: "agent:aluna", Spaces: []string{"owner"}, Writable: true}
	key := model.TaskConversationKey{SpaceID: "owner", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:demo"}
	write := func(id, turn, kind, event, quote string) (model.AgentNoteWrite, model.BeliefReceipt) {
		t.Helper()
		input := model.AgentNoteWrite{Action: "create", SpaceID: "owner", ContextID: project.ID, SessionID: "fixture", RequestID: id,
			RecordKind: model.RecordPlan, Assignee: "owner", Statement: id, Reason: "Reason for this decision",
			TransitionSource: &model.TaskSourceChoice{Kind: kind, Quote: quote},
			Decision:         &model.TaskDecisionLocation{Conversation: key, TurnID: turn}, OwnerEventID: event}
		r, err := s.WriteAgentNote(ctx, worker, input)
		if err != nil || r.Transition == nil || r.Transition.SourceState != model.TaskSourcePending {
			t.Fatalf("%s: %+v %v", id, r, err)
		}
		return input, r
	}
	ownerInput, ownerTask := write("owner-task", "t0001", model.TaskSourceOwnerTurn, "e000002", "Invoice")
	_, mismatch := write("wrong-quote", "t0001", model.TaskSourceOwnerTurn, "e000002", "not in the message")
	_, wrongTurn := write("wrong-turn", "t0002", model.TaskSourceOwnerTurn, "e000002", "")
	_, agentTask := write("agent-task", "t0001", model.TaskSourceAssistantTurn, "", "")
	_, manual := write("manual", "t0001", model.TaskSourceAssistantTurn, "", "")
	_, cutOff := write("cut-off", "t0003", model.TaskSourceAssistantTurn, "", "")

	path := filepath.Join(t.TempDir(), "demo.jsonl")
	line := 0
	appendRecord := func(turn, role, kind, text string, data map[string]any) {
		t.Helper()
		line++
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		row := map[string]any{"conversation_id": "demo", "event_id": fmt.Sprintf("e%06d", line), "turn_id": turn,
			"time": "2026-11-22T13:00:00Z", "role": role, "kind": kind, "text": text, "data": data}
		if err := json.NewEncoder(f).Encode(row); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	sync := func(origin string) {
		t.Helper()
		if _, err := s.SyncOnce(ctx, owner, "aluna", origin, "owner", path); err != nil {
			t.Fatal(err)
		}
	}
	step := func(r model.BeliefReceipt, want model.TaskSourceState) model.TaskTransition {
		t.Helper()
		p, err := s.TaskHistory(ctx, owner, model.TaskHistoryRequest{SpaceID: "owner", TaskID: r.Ref.ID})
		if err != nil || p.Task != r.Ref || p.TaskStatus != model.TaskCreated || p.TransitionCount != 1 || len(p.Transitions) != 1 || p.Transitions[0].SourceState != want {
			t.Fatalf("%s: %+v %v", want, p, err)
		}
		return p.Transitions[0]
	}

	appendRecord("", "system", "conversation_start", "", map[string]any{"Format": "aluna-journal/1"})
	appendRecord("t0001", "owner", "message", "Check Invoice A", nil)
	sync("foreign")
	step(ownerTask, model.TaskSourcePending)
	sync("mac")
	got := step(ownerTask, model.TaskSourceVerified)
	if got.Source.Role != "owner" || got.Source.Author != "owner" || got.Source.Ref.Revision != 1 ||
		got.Source.Span == nil || got.Source.Span.Start != 6 || got.Source.Quote != "Invoice" {
		t.Fatal(got.Source)
	}
	corrected, err := s.CorrectTaskTransitionSource(ctx, worker, model.TaskSourceCorrectionRequest{
		SpaceID: "owner", TaskID: manual.Ref.ID, Number: 1, ExpectedSourceVersion: 1, SessionID: "fixture", RequestID: "manual-correction",
		Source: model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: got.Source.Ref},
	})
	if err != nil || corrected.SourceVersion != 2 || corrected.SourceState != model.TaskSourceVerified || corrected.Source.Ref == nil {
		t.Fatal(corrected, err)
	}
	if src := step(mismatch, model.TaskSourceUnconfirmed).Source; src.Ref != nil {
		t.Fatal(src)
	}
	if src := step(wrongTurn, model.TaskSourceUnconfirmed).Source; src.Ref != nil {
		t.Fatal(src)
	}
	ownerInput.Decision, ownerInput.OwnerEventID = nil, ""
	replay, err := s.ReplayAgentNote(ctx, worker, ownerInput)
	if err != nil || replay == nil || !replay.Replayed || replay.Ref != ownerTask.Ref || replay.Status != ownerTask.Status ||
		replay.Transition.Number != ownerTask.Transition.Number || replay.Transition.TaskStatus != ownerTask.Transition.TaskStatus ||
		replay.Transition.SourceState != model.TaskSourceVerified {
		t.Fatal(replay, err)
	}
	appendRecord("t0001", "aluna", "message", "First result", nil)
	appendRecord("t0001", "aluna", "message", "Final verdict", nil)
	appendRecord("t0001", "aluna", "message", "Partial tail", map[string]any{"partial": true})
	appendRecord("t0002", "aluna", "message", "Another turn", nil)
	sync("mac")
	step(agentTask, model.TaskSourcePending)
	appendRecord("t0001", "system", "turn_interrupted", "", nil)
	appendRecord("t0003", "aluna", "message", "Only a fragment", map[string]any{"partial": true})
	appendRecord("t0003", "system", "turn_failed", "", nil)
	sync("mac")
	sync("mac")
	afterManual := step(manual, model.TaskSourceVerified)
	if *afterManual.Source.Ref != *corrected.Source.Ref || afterManual.SourceVersion != corrected.SourceVersion ||
		len(afterManual.SourceCorrections) != 1 || afterManual.SourceCorrections[0].PreviousSourceState != model.TaskSourcePending ||
		afterManual.SourceCorrections[0].PreviousSource.Kind != model.TaskSourceAssistantTurn {
		t.Fatal(afterManual)
	}
	agentSource := step(agentTask, model.TaskSourceVerified)
	if agentSource.Source.Role != "self_agent" || agentSource.Source.Author != "agent:aluna" || agentSource.Source.Ref.Revision != 1 ||
		agentSource.Source.Quote != "" || agentSource.SourceVersion != 2 {
		t.Fatal(agentSource.Source)
	}
	message, err := s.SourceAround(ctx, owner, model.SourceAroundRequest{Ref: *agentSource.Source.Ref})
	if err != nil || !slices.ContainsFunc(message.Items, func(item model.SourceMessage) bool {
		return item.Ref == *agentSource.Source.Ref && len(item.Parts) == 1 && item.Parts[0].Text == "Final verdict"
	}) {
		t.Fatal(message, err)
	}
	if src := step(cutOff, model.TaskSourceUnconfirmed).Source; src.Ref != nil {
		t.Fatal(src)
	}

	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(original), "Final verdict", "Edited verdict", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportPath(ctx, owner, "aluna", "mac", "owner", path); err != nil {
		t.Fatal(err)
	}
	after := step(agentTask, model.TaskSourceVerified)
	if *after.Source.Ref != *agentSource.Source.Ref || after.SourceVersion != agentSource.SourceVersion {
		t.Fatal(after)
	}
}
