package sqlite

import (
	"context"
	"fmt"
	"testing"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func TestJournalTaskSourceRequiresConversationAccessBeforeAndAfterImport(t *testing.T) {
	f := newFx(t)
	key := model.TaskConversationKey{SpaceID: "a", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:source"}
	decision := key
	decision.ExternalID = "aluna:session:decision"
	conversation := taskConversationID(key)
	denied := false
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if denied && r.Operation == policy.SourceRead && r.ObjectID == conversation {
			return model.ErrDenied
		}
		return nil
	}))
	writer := wctx{s: f.s, tx: f.s.db, auth: owner, space: "a"}
	// Exercise the source check on its own, with the independent decision readable.
	check := func(want model.TaskSourceState) {
		t.Helper()
		for _, kind := range []string{model.TaskSourceOwnerTurn, model.TaskSourceAssistantTurn} {
			var event string
			if kind == model.TaskSourceOwnerTurn {
				event = "e000001"
			}
			r := &model.TaskTransitionWrite{
				Decision: &model.TaskDecisionLocation{Conversation: decision, TurnID: "t1"},
				Source:   model.TaskSourceChoice{Kind: kind},
				Journal:  &model.TaskJournalSource{Conversation: key, TurnID: "t1", EventExternalID: event},
			}
			denied = false
			_, _, state, err := writer.prepareTaskSource(f.ctx, r, "owner")
			if err != nil || state != want {
				t.Fatal(kind, state, err)
			}
			denied = true
			_, _, _, err = writer.prepareTaskSource(f.ctx, r, "owner")
			is(t, err, model.ErrDenied, kind+" source conversation")
		}
	}
	check(model.TaskSourcePending)
	artifact := app.Artifact{ID: "journal", SpaceID: "a", Digest: hexSHA("journal"), Blob: hexSHA("journal-blob")}
	run, err := f.s.BeginImport(f.ctx, owner, "a", "aluna", "mac", "journal", []app.Artifact{artifact})
	if err != nil {
		t.Fatal(err)
	}
	batch := app.Batch{Conversations: []model.Conversation{
		{ID: conversation, SpaceID: key.SpaceID, Provider: key.Provider, Origin: key.Origin, ExternalID: key.ExternalID},
	}}
	for i, raw := range []string{
		`{"role":"owner","kind":"message","turn_id":"t1"}`,
		`{"role":"aluna","kind":"message","turn_id":"t1"}`,
		`{"role":"system","kind":"turn_completed","turn_id":"t1"}`,
	} {
		external := fmt.Sprintf("e%06d", i+1)
		batch.Events = append(batch.Events, model.Event{
			ID: app.EventID(key.SpaceID, key.Provider, key.Origin, key.ExternalID, external), ConversationID: conversation,
			ExternalID: external, ArtifactID: artifact.ID, Ordinal: int64(i + 1), Locator: external, Raw: []byte(raw),
		})
	}
	if _, err := f.s.CommitBatch(f.ctx, owner, run, "a", batch); err != nil {
		t.Fatal(err)
	}
	check(model.TaskSourceVerified)
}
