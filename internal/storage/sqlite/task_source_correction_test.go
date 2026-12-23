package sqlite

import (
	"errors"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestTaskSourceCorrectionReplaysAndPreservesPriorVersions(t *testing.T) {
	f := bfx(t)
	w := taskWrite(t, f)
	w.Transition.Source.Quote = textE1[:6]
	w.Transition.Source.Span = span("a/e1", 0, 6).Span
	base := mustRemember(t, f, w)
	first := model.TaskSourceCorrectionRequest{SpaceID: "a", TaskID: base.Ref.ID, Number: 1, ExpectedSourceVersion: 1,
		RequestID: "correction-one", SessionID: "fixture",
		Source: model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: &model.SourceRef{EventID: "a/e2", Revision: 1}}}
	second := first
	second.RequestID = "correction-two"
	second.Source = w.Transition.Source

	type result struct {
		request model.TaskSourceCorrectionRequest
		step    model.TaskTransition
		err     error
	}
	results := make(chan result, 2)
	for _, request := range []model.TaskSourceCorrectionRequest{first, second} {
		go func() {
			got, err := f.s.CorrectTaskTransitionSource(f.ctx, owner, request)
			results <- result{request, got, err}
		}()
	}
	var accepted result
	for range 2 {
		got := <-results
		if got.err == nil {
			accepted = got
		} else if !errors.Is(got.err, model.ErrConflict) {
			t.Fatal(got.err)
		}
	}
	if accepted.step.SourceVersion != 2 || accepted.step.Ref != base.Ref || accepted.step.Number != 1 {
		t.Fatal(accepted)
	}
	next := first
	next.RequestID, next.ExpectedSourceVersion = "correction-three", 2
	next.Source = model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: &model.SourceRef{EventID: "a/e1", Revision: 1}}
	newest, err := f.s.CorrectTaskTransitionSource(f.ctx, owner, next)
	if err != nil || newest.SourceVersion != 3 {
		t.Fatal(newest, err)
	}
	replayed, err := f.s.CorrectTaskTransitionSource(f.ctx, owner, accepted.request)
	if err != nil || replayed.SourceVersion != 2 || *replayed.Source.Ref != *accepted.step.Source.Ref {
		t.Fatal(replayed, accepted.step, err)
	}
	reused := accepted.request
	reused.ExpectedSourceVersion = 3
	_, err = f.s.CorrectTaskTransitionSource(f.ctx, owner, reused)
	is(t, err, model.ErrConflict, "changed correction repeats request id")
	p, err := f.s.TaskHistory(f.ctx, owner, model.TaskHistoryRequest{SpaceID: "a", TaskID: base.Ref.ID})
	if err != nil || p.TransitionCount != 1 || p.Task != base.Ref || p.TaskStatus != model.TaskCreated {
		t.Fatal(p, err)
	}
	history := p.Transitions[0].SourceCorrections
	if len(history) != 2 || history[0].PreviousSourceVersion != 2 || history[1].PreviousSourceVersion != 1 ||
		history[1].PreviousSource.Quote != textE1[:6] || history[1].Author != owner.Principal || history[1].RecordedAt.IsZero() {
		t.Fatal(history)
	}
}
