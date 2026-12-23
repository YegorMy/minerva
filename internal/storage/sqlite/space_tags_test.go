package sqlite

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// The pre-037 fixture has the same word under two local IDs, a tagged task,
// and a conversation assigned under two independent conversation-wide marks.
func TestSpaceTagMigrationAndLocalBindings(t *testing.T) {
	f := bfx(t)
	w := taskWrite(t, f)
	a := w.HomeContexts[0]
	other, err := f.s.WriteOwnerContext(f.ctx, owner, model.ContextWrite{SpaceID: "a", Action: "create", Name: "B"})
	if err != nil {
		t.Fatal(err)
	}
	tags := make([]model.TaskTag, 0, 2)
	marks := make([]model.OwnerMark, 0, 2)
	for _, area := range []string{a, other.ID} {
		tag, err := f.s.WriteTaskTag(f.ctx, owner, model.TaskTagWrite{Action: "create", SessionID: "legacy", SpaceID: "a", ContextID: area, Name: "rust"})
		if err != nil {
			t.Fatal(err)
		}
		tags = append(tags, tag)
		marks = append(marks, attachTagMark(t, f, "a/e1", area, "conversation", 0))
		_, err = f.s.WriteConversationTag(f.ctx, owner, model.ConversationTagWrite{Action: "assign", SpaceID: "a", SessionID: "legacy", ConversationID: "conv-a", TagID: tag.ID, ContextID: area})
		if err != nil {
			t.Fatal(err)
		}
	}
	w.Note.TagIDs = []string{tags[0].ID}
	task := mustRemember(t, f, w)
	if _, err := f.s.db.Exec(migrationFixture(t, "tags_v36.sql")); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	find := func(word string, want ...string) model.TagPage {
		t.Helper()
		page, err := f.s.FindTags(f.ctx, owner, model.TagFind{SpaceID: "a", Tag: word})
		if err != nil || page.Total != len(want) || len(page.Items) != len(want) {
			t.Fatal(word, page, err)
		}
		for i, id := range want {
			if page.Items[i].ID != id {
				t.Fatal(page.Items, want)
			}
		}
		return page
	}
	checkID := func(id string, want model.TagPage) {
		t.Helper()
		got, err := f.s.FindTags(f.ctx, owner, model.TagFind{SpaceID: "a", TagID: id})
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("tag %s: got %+v, want %+v, err %v", id, got, want, err)
		}
	}
	initial := find("RUST", "conv-a", task.Ref.ID)
	for _, tag := range tags {
		checkID(tag.ID, initial)
	}
	rust := initial.TagID
	if rust == "" || tags[0].ID == tags[1].ID || count(t, f.s, "SELECT count(*) FROM tag_changes WHERE actor IS NULL AND basis IS NULL AND recorded_at IS NULL") != 3 {
		t.Fatal("unexpected migrated assignments")
	}
	if n := count(t, f.s, "SELECT count(*) FROM pragma_foreign_key_check"); n != 0 {
		t.Fatal(n)
	}
	historical, err := f.s.OpenMemory(f.ctx, owner, task.Ref)
	if err != nil || !slices.Equal(historical.Belief.Note.TagIDs, []string{tags[0].ID}) {
		t.Fatal(historical, err)
	}
	for i, tag := range tags {
		list, err := f.s.ListTaggedConversations(f.ctx, owner, model.TaggedConversationRequest{SpaceID: "a", ContextID: tag.ContextID, TagID: tag.ID})
		if err != nil || len(list.Conversations) != 1 || list.Tag.ID != tags[i].ID {
			t.Fatal(list, err)
		}
	}
	conv := model.TagEdit{SpaceID: "a", Op: "tag", Kind: "conversation", ID: "conv-a", Tag: "compiler-test", RequestID: "new-conv", Source: &model.TaskSourceChoice{Kind: "self"}}
	if _, err := f.s.EditTag(f.ctx, owner, conv); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("ambiguous marked conversation", err)
	}
	conv.ContextID = a
	receiptConv, err := f.s.EditTag(f.ctx, owner, conv)
	if err != nil || !receiptConv.Changed || receiptConv.ContextID != a {
		t.Fatal(receiptConv, err)
	}
	find("compiler-test", "conv-a")
	if _, err := f.s.WriteTaskTag(f.ctx, owner, model.TaskTagWrite{SpaceID: "a", SessionID: "legacy", ContextID: a, ID: tags[0].ID, Action: "rename", Name: "compiler"}); err != nil {
		t.Fatal(err)
	}
	find("compiler", "conv-a", task.Ref.ID)
	find("rust", "conv-a")
	if _, err := f.s.WriteOwnerMark(f.ctx, owner, model.MarkWrite{SpaceID: "a", SessionID: "old-client", Action: "remove", MarkID: marks[0].ID, ExpectedRevision: marks[0].Revision}); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	retried, err := f.s.EditTag(f.ctx, owner, conv)
	if err != nil || !reflect.DeepEqual(retried, receiptConv) {
		t.Fatal("lost conversation receipt", retried, err)
	}
	fresh := conv
	fresh.RequestID = "after-detach"
	if _, err := f.s.EditTag(f.ctx, owner, fresh); !errors.Is(err, model.ErrConversationTagNeedsBinding) {
		t.Fatal("new assignment without a mark", err)
	}
	find("compiler-test")
	find("compiler", task.Ref.ID)
	find("rust", "conv-a")
	edit := model.TagEdit{SpaceID: "a", Op: "tag", Kind: "task", ID: task.Ref.ID, Tag: "rust", RequestID: "back", Source: &model.TaskSourceChoice{Kind: "self"}}
	receipt, err := f.s.EditTag(f.ctx, owner, edit)
	if err != nil || !receipt.Changed || receipt.TagID != rust {
		t.Fatal(receipt, err)
	}
	f.reopen()
	replay, err := f.s.EditTag(f.ctx, owner, edit)
	if err != nil || !reflect.DeepEqual(receipt, replay) {
		t.Fatal(replay, err)
	}
	edit.Tag = "other"
	if _, err = f.s.EditTag(f.ctx, owner, edit); !errors.Is(err, model.ErrRequestReused) {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM tag_changes WHERE kind='task' AND actor=? AND json_extract(basis,'$.kind')='self'", owner.Principal); n != 1 {
		t.Fatal(n)
	}
	// Merge duplicate local definitions. The surviving conversation and task
	// use one canonical definition, including when an older caller sends its old ID.
	if _, err = f.s.WriteOwnerContext(f.ctx, owner, model.ContextWrite{SpaceID: "a", Action: "merge", ID: other.ID, TargetID: a, RequestID: "merge", Source: &model.TaskSourceChoice{Kind: "self"}}); err != nil {
		t.Fatal(err)
	}
	find("rust", "conv-a", task.Ref.ID)
	list, err := f.s.ListTaggedConversations(f.ctx, owner, model.TaggedConversationRequest{SpaceID: "a", ContextID: other.ID, TagID: tags[1].ID})
	if err != nil || len(list.Conversations) != 1 {
		t.Fatal(list, err)
	}
	// A retained ID follows the surviving definition even after its word changes.
	if _, err := f.s.WriteTaskTag(f.ctx, owner, model.TaskTagWrite{SpaceID: "a", SessionID: "legacy", ContextID: a, ID: list.Tag.ID, Action: "rename", Name: "toolchain"}); err != nil {
		t.Fatal(err)
	}
	checkID(tags[1].ID, find("toolchain", "conv-a", task.Ref.ID))
	// The old area's ID cannot disclose the canonical tag to a reader who lost that area.
	hidden := other.ID
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.ObjectID == hidden {
			return model.ErrDenied
		}
		return nil
	}))
	checkID(tags[1].ID, model.TagPage{Items: []model.TaggedObject{}})
	for id, want := range map[string]error{a: model.ErrDenied, "conv-a": model.ErrNotFound} {
		hidden = id
		if got, err := f.s.EditTag(f.ctx, owner, conv); !errors.Is(err, want) || !reflect.DeepEqual(got, model.TagReceipt{}) {
			t.Fatal("inaccessible conversation receipt", got, err)
		}
	}
}
