package sqlite

import (
	"context"
	"slices"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestConversationTaskHistoryFiltersAndRedactsRelations(t *testing.T) {
	f := bfx(t)
	key := model.TaskConversationKey{SpaceID: "a", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:demo"}
	location := &model.TaskDecisionLocation{Conversation: key, TurnID: "t1"}
	conversation := taskConversationID(key)
	sourceID := app.EventID(key.SpaceID, key.Provider, key.Origin, key.ExternalID, "e000001")
	artifact := app.Artifact{ID: "journal", SpaceID: "a", Digest: hexSHA("journal"), Blob: hexSHA("journal-blob")}
	run, err := f.s.BeginImport(f.ctx, owner, "a", "aluna", "mac", "journal", []app.Artifact{artifact})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CommitBatch(f.ctx, owner, run, "a", app.Batch{
		Conversations: []model.Conversation{{ID: conversation, SpaceID: key.SpaceID, Provider: key.Provider, Origin: key.Origin, ExternalID: key.ExternalID}},
		Events: []model.Event{{ID: sourceID, ConversationID: conversation, ExternalID: "e000001", Role: "user", Kind: "text", Ordinal: 1, ArtifactID: artifact.ID,
			Raw: []byte(`{"role":"owner","kind":"message","turn_id":"t1"}`), Parts: []model.Part{{Kind: "text", Text: "Check delivery"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := taskWrite(t, f)
	w.Transition.Decision = location
	w.Transition.Source.Ref = &model.SourceRef{EventID: sourceID, Revision: 1}
	created := mustRemember(t, f, w)
	closeWrite := taskStep(w, created.Ref, model.TaskCompleted, "complete")
	closeWrite.Transition.Source.Ref = &model.SourceRef{EventID: "a/e1", Revision: 1}
	closed := mustRemember(t, f, closeWrite)
	other := w
	other.RequestID = "other"
	otherTransition := *w.Transition
	otherTransition.Decision = nil
	other.Transition = &otherTransition
	sourceOnly := mustRemember(t, f, other)
	request := model.ConversationTaskHistoryRequest{SpaceID: "a", ConversationID: conversation, Limit: 1}
	page, err := f.s.ConversationTaskHistory(f.ctx, owner, request)
	if err != nil || page.Total != 3 || len(page.Transitions) != 1 || page.Transitions[0].Ref != sourceOnly.Ref || page.NextBefore == nil ||
		!slices.Equal(page.Transitions[0].Relations, []string{model.TaskBasedOn}) {
		t.Fatal(page, err)
	}
	reopened := mustRemember(t, f, taskStep(w, closed.Ref, model.TaskReopened, "reopen"))
	request.Before = page.NextBefore
	page, err = f.s.ConversationTaskHistory(f.ctx, owner, request)
	if err != nil || page.Total != 4 || len(page.Transitions) != 1 || page.Transitions[0].Ref != closed.Ref || page.NextBefore == nil ||
		!slices.Equal(page.Transitions[0].Relations, []string{model.TaskDecidedHere}) {
		t.Fatal(page, err)
	}
	request.Before = page.NextBefore
	page, err = f.s.ConversationTaskHistory(f.ctx, owner, request)
	if err != nil || page.Total != 4 || len(page.Transitions) != 1 || page.Transitions[0].Ref != created.Ref || page.NextBefore != nil ||
		!slices.Equal(page.Transitions[0].Relations, []string{model.TaskDecidedHere, model.TaskBasedOn}) {
		t.Fatal(page, err)
	}
	request.Before, request.Limit, request.CreatedOnly = nil, 10, true
	page, err = f.s.ConversationTaskHistory(f.ctx, owner, request)
	if err != nil || page.Total != 2 || len(page.Transitions) != 2 {
		t.Fatal(page, err)
	}

	f.reopenGate(policy.GateFunc(func(_ context.Context, req policy.Request) error {
		if req.Auth.Principal == "reader" && req.Operation == policy.SourceRead && req.ObjectID == sourceID {
			return model.ErrDenied
		}
		return nil
	}))
	reader := model.Auth{Principal: "reader", Spaces: []string{"a"}}
	request.CreatedOnly = false
	page, err = f.s.ConversationTaskHistory(f.ctx, reader, request)
	if err != nil || page.Total != 3 || page.Transitions[0].Ref != reopened.Ref || page.Transitions[0].Source != nil ||
		!slices.Equal(page.Transitions[0].Relations, []string{model.TaskDecidedHere}) {
		t.Fatal(page, err)
	}
	request.Relation = model.TaskBasedOn
	page, err = f.s.ConversationTaskHistory(f.ctx, reader, request)
	if err != nil || page.Total != 0 || len(page.Transitions) != 0 {
		t.Fatal(page, err)
	}
	request.ConversationID = "conv-a"
	page, err = f.s.ConversationTaskHistory(f.ctx, reader, request)
	if err != nil || page.Total != 1 || page.Transitions[0].Ref != closed.Ref {
		t.Fatal(page, err)
	}
}
