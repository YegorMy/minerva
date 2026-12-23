package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/model"
)

func TestPinImportsOnlyCurrentJournalAndReplays(t *testing.T) {
	f := newTaskFixture(t)
	dir := t.TempDir()
	writeJournal := func(id string) {
		t.Helper()
		line := fmt.Sprintf("{\"conversation_id\":%q,\"event_id\":\"e000001\",\"turn_id\":\"turn\",\"time\":\"2026-11-29T12:00:00Z\",\"role\":\"owner\",\"kind\":\"message\",\"text\":\"Помни: чай без сахара\"}\n", id)
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeJournal("one")
	writeJournal("two")
	cfg := commandOptions{alunaRoot: dir, space: "personal", origin: "mac"}
	auth := model.Auth{Principal: "agent:aluna", Spaces: []string{"personal"}, Writable: true}
	importer := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	note := model.AgentNoteWrite{Action: "create", SpaceID: "personal", SessionID: "one", RequestID: "pin", Pinned: new(true), Statement: "Чай без сахара", Source: &model.NoteTurnSource{Kind: "owner_turn", Quote: "чай без сахара"},
		Decision: &model.TaskDecisionLocation{Conversation: model.TaskConversationKey{SpaceID: "personal", Provider: "aluna", Origin: "mac", ExternalID: aluna.SessionKey("one")}, TurnID: "turn"}, OwnerEventID: "e000001"}
	lookup := func(id string) error {
		_, err := f.svc.LookupCurrent(t.Context(), importer, model.LookupKey{Space: "personal", Provider: "aluna", Origin: "mac", ConversationExternalID: aluna.SessionKey(id), EventExternalID: "e000001"})
		return err
	}
	if err := lookup("one"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("before write: %v", err)
	}
	saved, err := writeOwnerNote(t.Context(), f.svc, auth, note, cfg)
	if err != nil || saved.PinUsage == nil || saved.Ref.Revision != 1 {
		t.Fatalf("current turn pin: %+v, %v", saved, err)
	}
	if err := lookup("two"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unrelated journal imported: %v", err)
	}
	found, err := f.svc.ReadMemo(t.Context(), auth, model.MemoRequest{SpaceID: "personal"})
	if err != nil || len(found.Global.Entries) != 1 {
		t.Fatal(found, err)
	}
	quote, err := f.svc.OpenSpan(t.Context(), auth, found.Global.Entries[0].Source)
	if err != nil || quote.Text != note.Source.Quote || quote.Role != "user" {
		t.Fatalf("citation: %+v, %v", quote, err)
	}
	retry := note
	retry.Decision, retry.OwnerEventID = nil, ""
	again, err := writeOwnerNote(t.Context(), f.svc, auth, retry, commandOptions{})
	if err != nil || !again.Replayed || again.Ref != saved.Ref || again.PinUsage == nil {
		t.Fatalf("replay: %+v, %v", again, err)
	}
	local := note
	local.ContextID, local.RequestID = f.project("Tea"), "local-pin"
	created, err := writeOwnerNote(t.Context(), f.svc, auth, local, cfg)
	if err != nil {
		t.Fatal(err)
	}
	local.ContextID, local.Action, local.ID, local.ExpectedRevision, local.RequestID = "", "update", created.Ref.ID, 1, "edit-local"
	edited, err := writeOwnerNote(t.Context(), f.svc, auth, local, cfg)
	if err != nil || edited.PinUsage == nil || edited.PinUsage.Scope != "context" {
		t.Fatalf("local edit: %+v, %v", edited, err)
	}
	local.Decision, local.OwnerEventID = nil, ""
	again, err = writeOwnerNote(t.Context(), f.svc, auth, local, commandOptions{})
	if err != nil || !again.Replayed || again.Ref != edited.Ref || again.PinUsage == nil || *again.PinUsage != *edited.PinUsage {
		t.Fatalf("local replay after the turn: %+v, %v", again, err)
	}
	wrong := note
	wrong.RequestID = "bad-quote"
	wrong.Source = &model.NoteTurnSource{Kind: "owner_turn", Quote: "unmentioned"}
	if _, err = writeOwnerNote(t.Context(), f.svc, auth, wrong, cfg); !errors.Is(err, model.ErrPinSourceQuote) {
		t.Fatalf("wrong quote: %v", err)
	}
	wrong.OwnerEventID = ""
	if _, err = writeOwnerNote(t.Context(), f.svc, auth, wrong, cfg); !errors.Is(err, model.ErrTaskOwnerMessageAbsent) {
		t.Fatalf("no owner: %v", err)
	}

	// Hold the ordinary root poll after its first (already current) file.
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	proceed := func() { unblock.Do(func() { close(release) }) }
	defer proceed()
	done := make(chan error, 1)
	go func() {
		var first sync.Once
		_, err := f.svc.SyncOnceWithOptions(t.Context(), importer, "aluna", "mac", "personal", dir, model.SyncOptions{Mode: model.SyncPoll, OnInput: func(_, _, _ string) { first.Do(func() { close(entered); <-release }) }})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("poll returned early: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("poll did not start")
	}
	two := note
	two.RequestID = "second"
	decision := *note.Decision
	decision.Conversation.ExternalID = aluna.SessionKey("two")
	two.Decision = &decision
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = writeOwnerNote(short, f.svc, auth, two, cfg)
	if !errors.Is(err, model.ErrPinSourcePending) {
		t.Fatalf("busy poll: %v", err)
	}
	result := make(chan error, 1)
	go func() { _, err := writeOwnerNote(t.Context(), f.svc, auth, two, cfg); result <- err }()
	proceed()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	againPoll, err := f.svc.SyncOnceMode(t.Context(), importer, "aluna", "mac", "personal", dir, model.SyncPoll)
	if err != nil || againPoll.Files == nil || againPoll.Files.Skipped != 2 || againPoll.Created+againPoll.Revised != 0 {
		t.Fatalf("cursors after concurrent poll: %+v, %v", againPoll, err)
	}
}
