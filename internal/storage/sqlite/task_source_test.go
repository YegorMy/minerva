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

// A side conversation imports like a main one. Its answer is the last complete
// aluna message of the turn, so a partial row before it never wins, and a turn
// with only a partial after its end is unconfirmed.
func TestSideChildAssistantTurnResolves(t *testing.T) {
	f := newFx(t)
	const turn = "t1"
	auth := `"author":{"participant":"aluna","engine":"claude","model":"claude-haiku-5-5"}`
	parent := `{"role":"agent","kind":"message","turn_id":"t1","data":{"author":{"participant":"owner-agent","engine":"claude","model":"claude-haiku-5-5"}}}`
	partial := `{"role":"aluna","kind":"message","turn_id":"t1","data":{"partial":true,` + auth + `}}`
	complete := `{"role":"aluna","kind":"message","turn_id":"t1","data":{` + auth + `}}`
	end := `{"role":"system","kind":"turn_completed","turn_id":"t1"}`
	commit := func(name string, rows ...string) model.TaskConversationKey {
		t.Helper()
		key := model.TaskConversationKey{SpaceID: "a", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:child-" + name}
		artifact := app.Artifact{ID: "child-" + name, SpaceID: "a", Digest: hexSHA(name), Blob: hexSHA(name + "-blob")}
		run, err := f.s.BeginImport(f.ctx, owner, "a", "aluna", "mac", name, []app.Artifact{artifact})
		if err != nil {
			t.Fatal(err)
		}
		conversation := taskConversationID(key)
		batch := app.Batch{Conversations: []model.Conversation{
			{ID: conversation, SpaceID: key.SpaceID, Provider: key.Provider, Origin: key.Origin, ExternalID: key.ExternalID},
		}}
		for i, raw := range rows {
			external := fmt.Sprintf("e%06d", i+1)
			batch.Events = append(batch.Events, model.Event{
				ID: app.EventID(key.SpaceID, key.Provider, key.Origin, key.ExternalID, external), ConversationID: conversation,
				ExternalID: external, ArtifactID: artifact.ID, Ordinal: int64(i + 1), Locator: external, Raw: []byte(raw),
			})
		}
		if _, err := f.s.CommitBatch(f.ctx, owner, run, "a", batch); err != nil {
			t.Fatal(err)
		}
		return key
	}
	resolve := func(key model.TaskConversationKey, kind string) (*model.TaskTransitionSource, model.TaskSourceState) {
		t.Helper()
		source := &model.TaskTransitionSource{TaskSourceChoice: model.TaskSourceChoice{Kind: kind}, Journal: &model.TaskJournalSource{Conversation: key, TurnID: turn}}
		state, err := resolveTaskJournalSource(f.ctx, f.s.db, source, "agent:aluna")
		if err != nil {
			t.Fatal(err)
		}
		return source, state
	}

	done := commit("done", parent, partial, complete, end)
	source, state := resolve(done, model.TaskSourceAssistantTurn)
	if state != model.TaskSourceVerified || source.Ref == nil || source.Ref.EventID != app.EventID("a", "aluna", "mac", done.ExternalID, "e000003") || source.Author != "agent:aluna" {
		t.Fatal(state, source.Ref, source.Author)
	}

	cut := commit("cut", parent, end, partial)
	if _, state := resolve(cut, model.TaskSourceAssistantTurn); state != model.TaskSourceUnconfirmed {
		t.Fatal(state)
	}

	// No owner message exists in a side turn, so an owner quote never verifies.
	source, state = resolve(done, model.TaskSourceOwnerTurn)
	if state == model.TaskSourceVerified || source.Ref != nil {
		t.Fatal(state, source.Ref)
	}
}
