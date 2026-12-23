package main

import (
	"context"
	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/policy"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
)

func TestPinnedMemoThroughOwner(t *testing.T) {
	f := newTaskFixture(t)
	f.client = testNoteClient(t, mcpOwner{data: f.env.data, timeout: 5 * time.Second, agent: "aluna", pinBudget: 3}, "personal")
	project := f.project("Project")
	empty := f.project("Empty")
	var renamed model.OwnerContext
	f.call("context_edit", model.ContextWrite{Action: "rename", SpaceID: "personal", ID: project, Name: "Current"}, &renamed)
	create := model.AgentNoteWrite{Action: "create", SpaceID: "personal", SessionID: "memo", RequestID: "global", RecordKind: "instruction", Pinned: new(true), Statement: "ёжики 🦔", Citations: []model.NoteCitation{f.citation}}
	var global, local, receipt model.BeliefReceipt
	f.call("memory_note", create, &global)
	if u := global.PinUsage; u == nil || u.Tokens != 3 || u.Budget != 3 || u.OverBudget || u.Scope != "global" {
		t.Fatalf("global usage: %+v", u)
	}
	create.ContextID, create.RequestID, create.Statement = project, "local", "лишний токен"
	f.call("memory_note", create, &local)
	if u := local.PinUsage; u == nil || u.Tokens != 4 || !u.OverBudget || u.Hint == "" || u.Scope != "context" {
		t.Fatalf("project usage: %+v", u)
	}
	f.call("memory_note", create, &receipt)
	if !receipt.Replayed || receipt.Ref != local.Ref || receipt.PinUsage == nil || *receipt.PinUsage != *local.PinUsage {
		t.Fatalf("pin replay: %+v", receipt)
	}
	var both model.MemoResult
	f.call("memory_memo", map[string]string{"context_name": "PROJECT"}, &both)
	if both.Context == nil || both.Context.ContextID != project || both.Context.Name != "Current" || len(both.Global.Entries) != 1 || len(both.Context.Entries) != 1 || both.Global.Tokens != 3 || both.Context.Tokens != 4 || both.Context.Budget != 3 {
		t.Fatalf("both: %+v", both)
	}
	item := both.Context.Entries[0]
	if item.Ref != local.Ref || item.Kind != create.RecordKind || item.Statement != create.Statement || item.Tokens != 4 || item.UpdatedAt.IsZero() || item.Source != f.citation.Span {
		t.Fatalf("entry: %+v", item)
	}
	client, err := ownerclient.Open(t.Context(), f.env.data)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	got, err := client.ReadMemo(t.Context(), model.MemoRequest{SpaceID: "personal", ContextName: "Empty"})
	if err != nil || got.Context == nil || got.Context.ContextID != empty || got.Context.Entries == nil || len(got.Context.Entries) != 0 || got.Context.Budget != 2000 || got.Global.Tokens != 3 {
		t.Fatalf("empty: %+v, %v", got, err)
	}
	got, err = client.ReadMemo(t.Context(), model.MemoRequest{SpaceID: "personal", ContextName: "Missing"})
	if err != nil || got.Context != nil || got.Global.Tokens != 3 {
		t.Fatalf("missing: %+v, %v", got, err)
	}
	got, err = client.ReadMemo(t.Context(), model.MemoRequest{SpaceID: "other", ContextName: "Current"})
	if err != nil || got.Context != nil || got.Global.Tokens != 0 {
		t.Fatalf("other space: %+v, %v", got, err)
	}
	edit := model.AgentNoteWrite{Action: "update", SpaceID: "personal", SessionID: "memo", RequestID: "edit", ID: local.Ref.ID, ExpectedRevision: 1, Statement: "новое"}
	f.call("memory_note", edit, &receipt)
	if receipt.PinUsage == nil || receipt.PinUsage.Scope != "context" || receipt.PinUsage.Tokens != 2 || receipt.Ref.Revision != 2 {
		t.Fatalf("preserved pin: %+v", receipt)
	}
	owner := model.Auth{Principal: "owner", Owner: true}
	history, err := f.svc.BeliefHistory(t.Context(), owner, local.Ref.ID)
	if err != nil || len(history) != 2 || history[0].Statement != create.Statement || history[1].Statement != edit.Statement {
		t.Fatalf("compression history: %+v, %v", history, err)
	}
	for _, rev := range history {
		if len(rev.Evidence) != 1 || rev.Evidence[0].Span == nil || *rev.Evidence[0].Span != f.citation.Span {
			t.Fatalf("revision %d lost its source", rev.Revision)
		}
	}
	edit.RequestID, edit.ExpectedRevision, edit.Statement, edit.Citations, edit.Pinned = "unpin", 2, "", nil, new(false)
	f.call("memory_note", edit, &receipt)
	if receipt.PinUsage == nil || receipt.PinUsage.Tokens != 0 {
		t.Fatalf("unpin: %+v", receipt)
	}
	saved, err := f.svc.OpenMemory(t.Context(), model.Auth{Principal: "owner", Owner: true}, receipt.Ref)
	if err != nil || saved.Belief.Status != model.StatusActive || saved.Belief.Statement != "новое" || saved.Belief.Note.Pinned {
		t.Fatalf("unpin lost note: %+v %v", saved, err)
	}
	uncited := edit
	uncited.Pinned, uncited.RequestID, uncited.ExpectedRevision, uncited.Statement = nil, "uncited", receipt.Ref.Revision, "изменено"
	if msg := f.call("memory_note", uncited, nil); !strings.Contains(msg, "provide exact citations") {
		t.Fatalf("uncited edit after unpin: %s", msg)
	}
	if _, err = f.svc.BuildBeliefIndex(t.Context(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical}); err != nil {
		t.Fatal(err)
	}
	found, err := f.svc.Recall(t.Context(), owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"новое"}})
	if err != nil || len(found.Items) != 1 || found.Items[0].Ref != receipt.Ref {
		t.Fatalf("recall after unpin: %+v, %v", found, err)
	}
	edit = model.AgentNoteWrite{Action: "update", SpaceID: "personal", SessionID: "memo", RequestID: "edit-global", ID: global.Ref.ID, ExpectedRevision: 1, Statement: "ёж"}
	f.call("memory_note", edit, &receipt)
	if receipt.PinUsage == nil || receipt.PinUsage.Scope != "global" || receipt.PinUsage.Tokens != 1 {
		t.Fatalf("global edit: %+v", receipt)
	}
	edit.RequestID, edit.ExpectedRevision, edit.Action, edit.Reason = "retire", 2, "retire", "superseded"
	f.call("memory_note", edit, &receipt)
	if receipt.PinUsage == nil || receipt.PinUsage.Tokens != 0 || receipt.Status != model.StatusArchived {
		t.Fatalf("retire: %+v", receipt)
	}
	f.call("memory_memo", map[string]string{"context_name": "Current"}, &both)
	if len(both.Global.Entries)+len(both.Context.Entries) != 0 {
		t.Fatalf("after unpin and retire: %+v", both)
	}
	task := f.task(project, "pin-task")
	task.Pinned = new(true)
	if msg := f.call("memory_note", task, nil); !strings.Contains(msg, "only non-task") {
		t.Fatalf("pinned task: %s", msg)
	}
}

func TestMemoRespectsSourceVisibility(t *testing.T) {
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(policy.GateFunc(func(ctx context.Context, r policy.Request) error {
		if r.Auth.Principal == "restricted" && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})))
	owner := model.Auth{Principal: "owner", Owner: true}
	input := model.AgentNoteWrite{Action: "create", SpaceID: "personal", SessionID: "memo", RecordKind: model.RecordPreference, Pinned: new(true), Citations: []model.NoteCitation{f.citation}}
	var written model.BeliefReceipt
	for _, text := range []string{"one", "two"} {
		input.RequestID, input.Statement = text, text
		f.call("memory_note", input, &written)
	}
	req := model.MemoRequest{SpaceID: "personal"}
	got, err := f.svc.ReadMemo(t.Context(), owner, req)
	if err != nil || len(got.Global.Entries) != 2 || got.Global.Entries[0].Ref != written.Ref || got.Global.Tokens != 2 {
		t.Fatalf("ordered heads: %+v, %v", got, err)
	}
	got, err = f.svc.ReadMemo(t.Context(), model.Auth{Principal: "restricted", Spaces: []string{"personal"}}, req)
	if err != nil || got.Global.Tokens != 0 || len(got.Global.Entries) != 0 {
		t.Fatalf("inaccessible source contributed to memo: %+v, %v", got, err)
	}
}
