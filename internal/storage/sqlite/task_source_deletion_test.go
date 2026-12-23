package sqlite

import (
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestTaskSourceDeletionErasesCurrentAndPreviousQuotes(t *testing.T) {
	f := bfx(t)
	w := taskWrite(t, f)
	w.Transition.Source.Quote = textE1[:6]
	w.Transition.Source.Span = span("a/e1", 0, 6).Span
	b := mustRemember(t, f, w)
	correction := model.TaskSourceCorrectionRequest{SpaceID: "a", TaskID: b.Ref.ID, Number: 1, ExpectedSourceVersion: 1,
		SessionID: "fixture", RequestID: "correction", Source: model.TaskSourceChoice{
			Kind: model.TaskSourceRef, Ref: &model.SourceRef{EventID: "a/e2", Revision: 1}, Quote: "unrelated",
			Span: span("a/e2", 0, len("unrelated")).Span,
		}}
	if _, err := f.s.CorrectTaskTransitionSource(f.ctx, owner, correction); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"art1", "art2"} {
		if _, err := f.s.DeleteArtifact(f.ctx, owner, id); err != nil {
			t.Fatal(err)
		}
	}
	p, err := f.s.TaskHistory(f.ctx, owner, model.TaskHistoryRequest{SpaceID: "a", TaskID: b.Ref.ID})
	if err != nil || p.TaskStatus != model.TaskCreated || p.TransitionCount != 1 || p.Task != b.Ref {
		t.Fatal(p, err)
	}
	step := p.Transitions[0]
	if step.Source != nil || !step.SourceUnavailable || len(step.SourceCorrections) != 1 ||
		step.SourceCorrections[0].PreviousSource != nil || !step.SourceCorrections[0].PreviousSourceUnavailable {
		t.Fatal(step)
	}
	if n := count(t, f.s, `SELECT count(*) FROM task_transitions WHERE source->>'$.quote' IS NOT NULL`); n != 0 {
		t.Fatal("current quote kept after deletion")
	}
	if n := count(t, f.s, `SELECT count(*) FROM task_source_corrections WHERE previous_source->>'$.quote' IS NOT NULL`); n != 0 {
		t.Fatal("previous quote kept after deletion")
	}
}
