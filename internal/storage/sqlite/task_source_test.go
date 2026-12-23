package sqlite

import (
	"context"
	"fmt"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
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

// The turn index follows imports, revision changes, deletion and migration of a
// store written before it existed, and ignores other providers.
func TestJournalTurnIndexFollowsRevisionsAndMigration(t *testing.T) {
	f := newFx(t)
	key := model.TaskConversationKey{SpaceID: "a", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:idx"}
	conversation := taskConversationID(key)
	id := func(n int) string { return app.EventID("a", "aluna", "mac", key.ExternalID, fmt.Sprintf("e%06d", n)) }
	run := 0
	commit := func(provider string, rows map[int]string) {
		t.Helper()
		run++
		name := fmt.Sprintf("idx%d", run)
		artifact := app.Artifact{ID: name, SpaceID: "a", Digest: hexSHA(name), Blob: hexSHA(name + "-blob")}
		r, err := f.s.BeginImport(f.ctx, owner, "a", provider, "mac", name, []app.Artifact{artifact})
		if err != nil {
			t.Fatal(err)
		}
		conv := conversation
		if provider != "aluna" {
			conv = "other-" + conversation
		}
		batch := app.Batch{Conversations: []model.Conversation{{ID: conv, SpaceID: "a", Provider: provider, Origin: "mac", ExternalID: key.ExternalID}}}
		for n := 1; n <= 5; n++ {
			if raw, ok := rows[n]; ok {
				external := fmt.Sprintf("e%06d", n)
				batch.Events = append(batch.Events, model.Event{
					ID: app.EventID("a", provider, "mac", key.ExternalID, external), ConversationID: conv,
					ExternalID: external, ArtifactID: artifact.ID, Ordinal: int64(n), Locator: external, Raw: []byte(raw),
				})
			}
		}
		if _, err := f.s.CommitBatch(f.ctx, owner, r, "a", batch); err != nil {
			t.Fatal(err)
		}
	}
	resolve := func(turn string) (string, model.TaskSourceState) {
		t.Helper()
		source := &model.TaskTransitionSource{TaskSourceChoice: model.TaskSourceChoice{Kind: model.TaskSourceAssistantTurn}, Journal: &model.TaskJournalSource{Conversation: key, TurnID: turn}}
		state, err := resolveTaskJournalSource(f.ctx, f.s.db, source, "agent:aluna")
		if err != nil {
			t.Fatal(err)
		}
		if source.Ref == nil {
			return "", state
		}
		return source.Ref.EventID, state
	}
	msg := `{"role":"aluna","kind":"message","turn_id":"t1"}`
	end := `{"role":"system","kind":"turn_completed","turn_id":"t1"}`
	commit("aluna", map[int]string{1: `{"role":"owner","kind":"message","turn_id":"t1"}`, 2: `{"role":"aluna","kind":"message","turn_id":"t1","data":{"partial":true}}`, 3: `{"role":"aluna","kind":"message","turn_id":"t2"}`})
	if _, s := resolve("t1"); s != model.TaskSourcePending {
		t.Fatal(s)
	}
	commit("other", map[int]string{1: msg, 2: end})
	if n := count(t, f.s, "SELECT count(*) FROM journal_turn_events WHERE conversation_id LIKE 'other-%'"); n != 0 {
		t.Fatal("other provider indexed", n)
	}
	check := func(want string, state model.TaskSourceState) {
		t.Helper()
		if got, s := resolve("t1"); got != want || s != state {
			t.Fatal(got, s, want, state)
		}
	}
	// The complete message arrives before the end marker, then a later revision of the end.
	commit("aluna", map[int]string{4: msg, 5: end})
	check(id(4), model.TaskSourceVerified)
	// Changing the turn of the answer, then its role, leaves only a partial before the end.
	commit("aluna", map[int]string{4: `{"role":"aluna","kind":"message","turn_id":"t9"}`})
	check("", model.TaskSourceUnconfirmed)
	commit("aluna", map[int]string{4: msg})
	check(id(4), model.TaskSourceVerified)
	commit("aluna", map[int]string{4: `{"role":"owner","kind":"message","turn_id":"t1"}`})
	check("", model.TaskSourceUnconfirmed)
	commit("aluna", map[int]string{4: msg})
	// A deleted answer drops out; a store from before 038 is filled from its current revisions only.
	if n := count(t, f.s, "SELECT count(*) FROM journal_turn_events"); n != 3 {
		t.Fatal("one row per live indexed event, got", n)
	}
	if _, err := f.s.db.Exec(`DROP TRIGGER journal_turn_revision; DROP TABLE journal_turn_events; DROP TABLE journal_area_state; DROP TABLE journal_area_segments; DROP TABLE journal_area_marks; PRAGMA user_version=37;`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	check(id(4), model.TaskSourceVerified)
	if n := count(t, f.s, "SELECT count(*) FROM journal_turn_events"); n != 3 {
		t.Fatal("backfill rows", n)
	}
	if _, err := f.s.db.Exec(`UPDATE events SET deleted=1 WHERE id=?; DELETE FROM occurrences WHERE event_id=?; DELETE FROM event_revisions WHERE event_id=?`, id(4), id(4), id(4)); err != nil {
		t.Fatal(err)
	}
	check("", model.TaskSourceUnconfirmed)
	if n := count(t, f.s, "SELECT count(*) FROM journal_turn_events WHERE event_id=?", id(4)); n != 0 {
		t.Fatal("revision delete left index row", n)
	}
}
