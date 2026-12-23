package sqlite

import (
	"context"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func tagProject(t *testing.T, f *fx, name string) model.TaskTag {
	t.Helper()
	project, err := f.s.WriteOwnerContext(f.ctx, owner, model.ContextWrite{SpaceID: "a", Action: "create", Name: name})
	if err != nil {
		t.Fatal(err)
	}
	tag, err := f.s.WriteTaskTag(f.ctx, owner, model.TaskTagWrite{SpaceID: "a", ContextID: project.ID, SessionID: "fixture", Action: "create", Name: "Release"})
	if err != nil {
		t.Fatal(err)
	}
	return tag
}

func attachTagMark(t *testing.T, f *fx, event, project, scope string, expected int64) model.OwnerMark {
	t.Helper()
	m, err := f.s.WriteOwnerMark(f.ctx, owner, model.MarkWrite{SpaceID: "a", SessionID: "fixture", Action: "attach", ContextID: project,
		Scope: scope, ExpectedRevision: expected, Evidence: &model.SourceRef{EventID: event, Revision: 1}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestConversationTagAssignmentsFollowProjectBindings(t *testing.T) {
	f := bfx(t)
	one := tagProject(t, f, "Project")
	two := tagProject(t, f, "Infrastructure")
	if one.ID == two.ID {
		t.Fatal("same-named tags collided")
	}
	assign := model.ConversationTagWrite{SpaceID: "a", ContextID: one.ContextID, ConversationID: "conv-a", TagID: one.ID, Action: "assign", SessionID: "fixture"}
	_, err := f.s.WriteConversationTag(f.ctx, owner, assign)
	is(t, err, model.ErrConversationTagNeedsBinding, "conversation has no project")
	point := attachTagMark(t, f, "a/e2", one.ContextID, "point", 0)
	_, err = f.s.WriteConversationTag(f.ctx, owner, assign)
	is(t, err, model.ErrConversationTagNeedsBinding, "point mark cannot support a tag")
	binding := attachTagMark(t, f, "a/e1", one.ContextID, "conversation", 0)
	attachTagMark(t, f, "a/e1", two.ContextID, "conversation", 0)
	marks, err := f.s.FindOwnerMarks(f.ctx, owner, model.MarkLookup{SpaceID: "a", Evidence: &point.Evidence})
	if err != nil || len(marks.Marks) != 3 || len(marks.ConversationContexts) != 2 || len(marks.MessageMarks) != 1 ||
		marks.MessageMarks[0].ID != point.ID {
		t.Fatal(marks, err)
	}
	marks, err = f.s.FindOwnerMarks(f.ctx, owner, model.MarkLookup{SpaceID: "a", ConversationID: "conv-a"})
	if err != nil || len(marks.Marks) != 2 || len(marks.ConversationContexts) != 2 || len(marks.MessageMarks) != 0 {
		t.Fatal(marks, err)
	}
	assignTwo := assign
	assignTwo.ContextID, assignTwo.TagID = two.ContextID, two.ID
	for _, req := range []model.ConversationTagWrite{assign, assign, assignTwo} {
		got, err := f.s.WriteConversationTag(f.ctx, owner, req)
		if err != nil || !got.Assigned || got.Tag.ID != req.TagID {
			t.Fatal(got, err)
		}
	}
	if n := count(t, f.s, "SELECT count(*) FROM audit_events WHERE operation='conversation_tag.assign'"); n != 2 {
		t.Fatalf("assignment retries wrote %d audit events", n)
	}
	w := taskWrite(t, f)
	w.Note.TagIDs = []string{one.ID}
	mustRemember(t, f, w)

	list := func(tag model.TaskTag, want int) {
		t.Helper()
		page, err := f.s.ListTaggedConversations(f.ctx, owner, model.TaggedConversationRequest{
			SpaceID: "a", ContextID: tag.ContextID, TagName: " release ",
		})
		if err != nil || page.Tag.ID != tag.ID || len(page.Conversations) != want || (want == 1 && page.Conversations[0].ConversationID != "conv-a") {
			t.Fatal(page, err)
		}
	}
	list(one, 1)
	list(two, 1)
	remove := assignTwo
	remove.Action = "remove"
	for range 2 {
		got, err := f.s.WriteConversationTag(f.ctx, owner, remove)
		if err != nil || got.Assigned {
			t.Fatal(got, err)
		}
	}
	list(one, 1)
	list(two, 0)
	if _, err := f.s.WriteConversationTag(f.ctx, owner, assignTwo); err != nil {
		t.Fatal(err)
	}

	removed, err := f.s.WriteOwnerMark(f.ctx, owner, model.MarkWrite{SpaceID: "a", SessionID: "fixture",
		Action: "remove", MarkID: binding.ID, ExpectedRevision: binding.Revision})
	if err != nil || removed.Active {
		t.Fatal(removed, err)
	}
	list(one, 0)
	list(two, 1)
	attachTagMark(t, f, "a/e1", one.ContextID, "conversation", removed.Revision)
	list(one, 0)
	if tasks, err := f.s.ListTasks(f.ctx, owner, model.TaskListRequest{SpaceID: "a", TagName: "Release"}); err != nil || tasks.Total != 1 {
		t.Fatal(tasks, err)
	}
	if _, err := f.s.WriteConversationTag(f.ctx, owner, assign); err != nil {
		t.Fatal(err)
	}
	list(one, 1)
}

func TestConversationTagErasureDropsOnlyLostBindings(t *testing.T) {
	f := bfx(t)
	one := tagProject(t, f, "One")
	two := tagProject(t, f, "Two")
	attachTagMark(t, f, "a/e1", one.ContextID, "conversation", 0)
	attachTagMark(t, f, "a/e2", two.ContextID, "conversation", 0)
	for _, tag := range []model.TaskTag{one, two} {
		_, err := f.s.WriteConversationTag(f.ctx, owner, model.ConversationTagWrite{
			SpaceID: "a", ContextID: tag.ContextID, ConversationID: "conv-a", TagID: tag.ID, Action: "assign", SessionID: "fixture",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	if n := count(t, f.s, "SELECT count(*) FROM conversation_tags WHERE conversation_id='conv-a'"); n != 1 {
		t.Fatal("wrong number of assignments survived", n)
	}
	attachTagMark(t, f, "a/e2", one.ContextID, "conversation", 0)
	for i, tag := range []model.TaskTag{one, two} {
		p, err := f.s.ListTaggedConversations(f.ctx, owner, model.TaggedConversationRequest{SpaceID: "a", ContextID: tag.ContextID, TagID: tag.ID})
		if err != nil || len(p.Conversations) != i {
			t.Fatal(p, err)
		}
	}
}

func TestTaggedConversationsPageSkipsHiddenConversations(t *testing.T) {
	f := newFx(t)
	tag := tagProject(t, f, "Project")
	artifact := app.Artifact{ID: "journal", SpaceID: "a", Digest: hexSHA("journal"), Blob: hexSHA("journal-blob")}
	run, err := f.s.BeginImport(f.ctx, owner, "a", "fix", "fixture", "journal", []app.Artifact{artifact})
	if err != nil {
		t.Fatal(err)
	}
	var batch app.Batch
	for _, id := range []string{"conv-0", "conv-1", "conv-2"} {
		batch.Conversations = append(batch.Conversations, model.Conversation{ID: id, SpaceID: "a", Provider: "fix", Origin: "fixture", ExternalID: id, Title: id})
		batch.Events = append(batch.Events, model.Event{ID: id + "/event", ConversationID: id, ExternalID: "event", ArtifactID: artifact.ID})
	}
	if _, err := f.s.CommitBatch(f.ctx, owner, run, "a", batch); err != nil {
		t.Fatal(err)
	}
	for _, c := range batch.Conversations {
		attachTagMark(t, f, c.ID+"/event", tag.ContextID, "conversation", 0)
		_, err := f.s.WriteConversationTag(f.ctx, owner, model.ConversationTagWrite{
			SpaceID: "a", ContextID: tag.ContextID, ConversationID: c.ID, TagID: tag.ID, Action: "assign", SessionID: "fixture",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	f.reopenGate(policy.GateFunc(func(_ context.Context, req policy.Request) error {
		if req.Auth.Principal == "reader" && req.Operation == policy.SourceRead && req.ObjectID == "conv-1/event" {
			return model.ErrDenied
		}
		return nil
	}))
	reader := model.Auth{Principal: "reader", Spaces: []string{"a"}}
	req := model.TaggedConversationRequest{SpaceID: "a", ContextID: tag.ContextID, TagID: tag.ID, Limit: 1}
	page, err := f.s.ListTaggedConversations(f.ctx, reader, req)
	if err != nil || len(page.Conversations) != 1 || page.Conversations[0].ConversationID != "conv-0" || page.NextAfter != "conv-0" {
		t.Fatal(page, err)
	}
	req.After = page.NextAfter
	page, err = f.s.ListTaggedConversations(f.ctx, reader, req)
	if err != nil || len(page.Conversations) != 1 || page.Conversations[0].ConversationID != "conv-2" || page.NextAfter != "" {
		t.Fatal(page, err)
	}
	reader.Spaces = []string{"b"}
	_, err = f.s.ListTaggedConversations(f.ctx, reader, req)
	is(t, err, model.ErrDenied, "another space")
}

func TestConversationTagSurvivesOtherLiveBindingAfterProjectMerge(t *testing.T) {
	f := bfx(t)
	tag := tagProject(t, f, "Primary")
	other, err := f.s.WriteOwnerContext(f.ctx, owner, model.ContextWrite{SpaceID: "a", Action: "create", Name: "Secondary"})
	if err != nil {
		t.Fatal(err)
	}
	first := attachTagMark(t, f, "a/e1", tag.ContextID, "conversation", 0)
	second := attachTagMark(t, f, "a/e2", other.ID, "conversation", 0)
	_, err = f.s.WriteOwnerContext(f.ctx, owner, model.ContextWrite{SpaceID: "a", Action: "merge", ID: other.ID, TargetID: tag.ContextID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.WriteConversationTag(f.ctx, owner, model.ConversationTagWrite{
		SpaceID: "a", ContextID: tag.ContextID, ConversationID: "conv-a", TagID: tag.ID, Action: "assign", SessionID: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, mark := range []model.OwnerMark{first, second} {
		_, err := f.s.WriteOwnerMark(f.ctx, owner, model.MarkWrite{
			SpaceID: "a", SessionID: "fixture", Action: "remove", MarkID: mark.ID, ExpectedRevision: mark.Revision,
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := count(t, f.s, "SELECT count(*) FROM conversation_tags WHERE tag_id=?", tag.ID); n != 1-i {
			t.Fatalf("after removing %d marks, got %d assignments", i+1, n)
		}
	}
}
