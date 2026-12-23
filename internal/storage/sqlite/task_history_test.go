package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func taskWrite(t *testing.T, f *fx) model.BeliefWrite {
	t.Helper()
	p, err := f.s.WriteOwnerContext(f.ctx, owner, model.ContextWrite{SpaceID: "a", Action: "create", Name: "Project"})
	if err != nil {
		t.Fatal(err)
	}
	ref := model.SourceRef{EventID: "a/e1", Revision: 1}
	return model.BeliefWrite{SpaceID: "a", RequestID: "create", Statement: "Check the invoice", RecordKind: model.RecordCommitment,
		Status: model.StatusActive, Basis: model.BasisUnsupported, Attribution: model.AttributionAssistant,
		HomeContexts: []string{p.ID}, Note: &model.NoteDetails{Assignee: "owner"},
		Transition: &model.TaskTransitionWrite{TaskStatus: model.TaskCreated, Source: model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: &ref}}}
}

func taskStep(w model.BeliefWrite, from model.MemoryRef, status model.TaskStatus, request string) model.BeliefWrite {
	w.ID, w.ExpectedRevision, w.Status, w.RequestID = from.ID, from.Revision, status.BeliefStatus(), request
	w.Reason = "New information"
	t := *w.Transition
	t.TaskStatus = status
	w.Transition = &t
	return w
}

func TestTaskHistoryStablePagesAndReopen(t *testing.T) {
	f := bfx(t)
	w := taskWrite(t, f)
	created := mustRemember(t, f, w)
	if created.Transition == nil || *created.Transition != (model.TaskTransitionReceipt{Number: 1, TaskStatus: model.TaskCreated, SourceState: model.TaskSourceVerified}) {
		t.Fatal(created)
	}
	metadata := w
	metadata.ID, metadata.ExpectedRevision, metadata.RequestID, metadata.Transition = created.Ref.ID, 1, "edit", nil
	metadata.Statement = "Check the updated invoice"
	ref := mustRemember(t, f, metadata)
	if ref.Transition != nil {
		t.Fatal(ref)
	}
	for i, state := range []model.TaskStatus{model.TaskCompleted, model.TaskReopened, model.TaskCancelled, model.TaskReopened} {
		ref = mustRemember(t, f, taskStep(w, ref.Ref, state, fmt.Sprint(i)))
		if ref.Transition.Number != int64(i+2) {
			t.Fatal(ref)
		}
	}
	r := model.TaskHistoryRequest{SpaceID: "a", TaskID: created.Ref.ID, Limit: 2}
	page, err := f.s.TaskHistory(f.ctx, owner, r)
	if err != nil || page.TaskStatus != model.TaskReopened || page.TransitionCount != 5 ||
		page.NextBefore != 4 || len(page.Transitions) != 2 || page.Transitions[0].Number != 5 ||
		page.Transitions[0].PreviousStatus != model.TaskCancelled || page.Transitions[0].Ref.Revision != 6 {
		t.Fatal(page, err)
	}
	retired := taskStep(w, ref.Ref, model.TaskRetired, "retire")
	closed := mustRemember(t, f, retired)
	again := mustRemember(t, f, retired)
	if !again.Replayed || again.Ref != closed.Ref || *again.Transition != *closed.Transition {
		t.Fatal(again, closed)
	}
	_, err = f.s.Remember(f.ctx, owner, taskStep(w, closed.Ref, model.TaskReopened, "terminal"))
	is(t, err, model.ErrConflict, "retirement is terminal")
	for _, want := range [][]int64{{3, 2}, {1}} {
		r.Before = page.NextBefore
		page, err = f.s.TaskHistory(f.ctx, owner, r)
		if err != nil || page.TransitionCount != 6 || page.TaskStatus != model.TaskRetired || len(page.Transitions) != len(want) {
			t.Fatal(page, err)
		}
		for i, number := range want {
			if page.Transitions[i].Number != number {
				t.Fatal(page.Transitions)
			}
		}
	}
	if page.NextBefore != 0 || page.Transitions[0].TaskStatus != model.TaskCreated {
		t.Fatal(page)
	}
}

func TestTaskTransitionRejectsUntrackedChangesAndRacingWriters(t *testing.T) {
	f := bfx(t)
	w := taskWrite(t, f)
	without := w
	without.Transition = nil
	_, err := f.s.Remember(f.ctx, owner, without)
	is(t, err, model.ErrTaskSourceRequired, "a first task step needs an explicit source")
	r := mustRemember(t, f, w)
	untracked := taskStep(w, r.Ref, model.TaskCompleted, "untracked")
	untracked.Transition = nil
	_, err = f.s.Remember(f.ctx, owner, untracked)
	is(t, err, model.ErrTaskSourceRequired, "direct status write")
	scope := model.Scope{Note: "Narrow to invoices"}
	untracked.Scope, untracked.RequestID = scope, ""
	_, err = f.s.Revise(f.ctx, owner, model.ReviseRequest{SpaceID: "a", RequestID: "revise",
		Correction: model.CorrectionWrite{Targets: []model.MemoryRef{r.Ref}, Outcome: model.OutcomeNarrowed, Scope: &scope, Rejected: "All work", Reason: "Narrowing"},
		Writes:     []model.BeliefWrite{untracked}})
	is(t, err, model.ErrTaskSourceRequired, "Revise status write")

	errs := make(chan error, 2)
	for _, status := range []model.TaskStatus{model.TaskCompleted, model.TaskCancelled} {
		go func() {
			_, err := f.s.Remember(f.ctx, owner, taskStep(w, r.Ref, status, string(status)))
			errs <- err
		}()
	}
	wins := 0
	for range 2 {
		err := <-errs
		if err == nil {
			wins++
		} else if !errors.Is(err, model.ErrConflict) {
			t.Fatal(err)
		}
	}
	page, err := f.s.TaskHistory(f.ctx, owner, model.TaskHistoryRequest{SpaceID: "a", TaskID: r.Ref.ID})
	if err != nil || wins != 1 || page.TransitionCount != 2 || page.Task.Revision != 2 {
		t.Fatal(page, wins, err)
	}
}

func TestTaskHistorySeparatesSourceAndDecisionAccess(t *testing.T) {
	f := bfx(t)
	w := taskWrite(t, f)
	w.Transition.Decision = &model.TaskDecisionLocation{Conversation: model.TaskConversationKey{SpaceID: "a", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:example"}, TurnID: "t1"}
	w.Transition.Source.Span = span("a/e1", 0, 6).Span
	w.Transition.Source.Quote = "wrong!"
	_, err := f.s.Remember(f.ctx, owner, w)
	is(t, err, model.ErrInvalid, "mismatched source quote")
	w.Transition.Source.Quote = textE1[:6]
	r := mustRemember(t, f, w)
	decision := taskConversationID(w.Transition.Decision.Conversation)
	reader := model.Auth{Principal: "reader", Spaces: []string{"a"}}
	var denied string
	f.reopenGate(policy.GateFunc(func(_ context.Context, req policy.Request) error {
		if req.Auth.Principal == reader.Principal && req.ObjectID == denied {
			return model.ErrDenied
		}
		return nil
	}))
	request := model.TaskHistoryRequest{SpaceID: "a", TaskID: r.Ref.ID}
	denied = "a/e1"
	p, err := f.s.TaskHistory(f.ctx, reader, request)
	if err != nil || p.TransitionCount != 1 || p.TaskStatus != model.TaskCreated || p.Transitions[0].Source != nil ||
		p.Transitions[0].SourceState != "" || p.Transitions[0].DecisionConversationID != decision {
		t.Fatal(p, err)
	}
	denied = decision
	p, err = f.s.TaskHistory(f.ctx, reader, request)
	if err != nil || p.Transitions[0].Source == nil || p.Transitions[0].Decision != nil || p.Transitions[0].DecisionConversationID != "" {
		t.Fatal(p, err)
	}
	denied = w.HomeContexts[0]
	_, err = f.s.TaskHistory(f.ctx, reader, request)
	is(t, err, model.ErrDenied, "project access")
}

func TestTaskHistoryMigrationPreservesArchivedTask(t *testing.T) {
	f := bfx(t)
	w := taskWrite(t, f)
	w.Basis, w.Attribution = model.BasisReported, model.AttributionUser
	w.Evidence = []model.EvidenceRef{span("a/e1", 0, 5), span("a/e2", 0, 5)}
	r := mustRemember(t, f, w)
	archived := mustRemember(t, f, taskStep(w, r.Ref, model.TaskRetired, "old archive"))
	if _, err := f.s.db.Exec(beforeCards(t) + `DROP TABLE task_source_corrections; DROP TABLE task_transitions; DROP TABLE conversation_tags; PRAGMA user_version=29`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.reopen()
		p, err := f.s.TaskHistory(f.ctx, owner, model.TaskHistoryRequest{SpaceID: "a", TaskID: r.Ref.ID})
		if err != nil || p.Task != archived.Ref || p.TransitionCount != 1 || p.TaskStatus != model.TaskArchivedUnknown ||
			!p.Transitions[0].Baseline || p.Transitions[0].Source != nil || p.Transitions[0].Author != "" {
			t.Fatal(p, err)
		}
		h, err := f.s.BeliefHistory(f.ctx, owner, r.Ref.ID)
		if err != nil || len(h) != 2 || h[1].Status != model.StatusArchived || len(h[1].Evidence) != 2 {
			t.Fatal(h, err)
		}
	}
	reopened := mustRemember(t, f, taskStep(w, archived.Ref, model.TaskReopened, "ready"))
	if reopened.Ref.ID != r.Ref.ID || reopened.Transition.Number != 2 {
		t.Fatal(reopened)
	}
}
