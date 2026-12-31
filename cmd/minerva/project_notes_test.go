package main

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestProjectNotesFromDraftToCatalog(t *testing.T) {
	f := newTaskFixture(t)
	a, b := f.project("Fasterus"), f.project("Personal")
	w := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "draft", Action: "draft", Topic: "Research", Title: "Source note", Body: "an independent inference"}
	var receipt model.ProjectNoteReceipt
	var page model.ProjectNotePage
	q := model.ProjectNoteLookup{SpaceID: "personal", ContextID: a}
	f.call("project_note_write", w, nil)
	f.client = namedNoteClient(t, f.env, "aluna")
	f.call("project_note_write", w, &receipt)
	id := receipt.ID
	f.call("project_note_write", w, &receipt)
	if !receipt.Replayed || receipt.ID != id {
		t.Fatal(receipt)
	}
	f.client = namedNoteClient(t, f.env, "aluna")
	q.Drafts = true
	f.call("project_note_read", q, &page)
	if len(page.Entries) != 1 || page.Entries[0].ID != id {
		t.Fatal(page)
	}
	q.Drafts = false
	f.call("project_note_read", q, &page)
	if len(page.Entries) != 0 || len(page.Sections) != 0 {
		t.Fatal(page)
	}
	f.client = namedNoteClient(t, f.env, "codex")
	q.Drafts = true
	f.call("project_note_read", q, &page)
	if len(page.Entries) != 0 {
		t.Fatal(page)
	}
	q.Drafts, q.ID = false, id
	f.call("project_note_read", q, nil)
	w.ID, w.ExpectedRevision, w.RequestID, w.Action = id, 1, "publish", "publish"
	w.Citations = []model.NoteCitation{f.citation}
	f.call("project_note_write", w, nil)
	f.client = namedNoteClient(t, f.env, "aluna")
	wrong := w
	wrong.Citations = []model.NoteCitation{{Span: f.citation.Span, Quote: strings.Repeat("x", len(f.citation.Quote))}}
	f.call("project_note_write", wrong, nil)
	f.call("project_note_write", w, &receipt)
	f.call("project_note_write", w, &receipt)
	if !receipt.Replayed || receipt.Revision != 2 {
		t.Fatal(receipt)
	}
	w.RequestID = "competing"
	f.call("project_note_write", w, nil)
	f.client = noteClient(t, f.env)
	q.Revision = 1
	f.call("project_note_read", q, nil) // publishing cannot expose the earlier private draft
	q.Revision = 0
	f.call("project_note_read", q, &page)
	q.ContextID = ""
	f.call("project_note_read", q, &page)
	n := page.Note
	if n == nil || n.Author != "agent:aluna" || len(n.Sources) != 1 || n.Sources[0].Quote != f.citation.Quote || n.Sources[0].Role != "user" || n.State != "published" {
		t.Fatal(n)
	}
	q.ContextID = b
	f.call("project_note_read", q, nil)
	q.ID = ""
	f.call("project_note_read", q, &page)
	if len(page.Entries) != 0 {
		t.Fatal(page)
	}
	f.client = namedNoteClient(t, f.env, "aluna")
	w.ExpectedRevision, w.Topic, w.RequestID = 2, "Deployment", "move"
	f.call("project_note_write", w, &receipt)
	w.ID, w.ExpectedRevision, w.RequestID = " ", 0, "bad"
	f.call("project_note_write", w, nil)
	w.ID, w.RequestID, w.ContextID = "", "second", b
	f.call("project_note_write", w, &receipt)
	f.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "merge", ID: a, TargetID: b}, new(model.OwnerContext))
	q.ContextID, q.Author, q.Topic, q.Limit = a, "aluna", "Deployment", 1
	f.call("project_note_read", q, &page)
	if len(page.Sections) != 1 || page.Sections[0].Count != 2 || page.Entries[0].ContextID != b || page.Next == "" {
		t.Fatal(page)
	}
	first := page.Entries[0].ID
	q.AfterID = page.Next
	f.call("project_note_read", q, &page)
	if page.Next != "" || len(page.Entries) != 1 || page.Entries[0].ID == first {
		t.Fatal(page)
	}
	q = model.ProjectNoteLookup{SpaceID: "personal", ContextID: b, ID: id}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.env.data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var artifact string
	if err = db.QueryRow("SELECT artifact_id FROM event_revisions WHERE event_id=? AND revision=?", f.citation.Span.EventID, f.citation.Span.Revision).Scan(&artifact); err != nil {
		t.Fatal(err)
	}
	if _, err = f.svc.DeleteArtifact(t.Context(), model.Auth{Principal: "owner", Owner: true}, artifact); err != nil {
		t.Fatal(err)
	}
	f.call("project_note_read", q, &page)
	if page.Note.Body != w.Body || len(page.Note.Sources) != 1 || !page.Note.Sources[0].Unavailable || page.Note.Sources[0].Quote != "" || page.Note.Sources[0].Span != nil {
		t.Fatal(page)
	}
	retire := model.ProjectNoteWrite{Action: "retire", SpaceID: "personal", ContextID: b, SessionID: "two", ID: id, ExpectedRevision: 3, RequestID: "retire"}
	f.call("project_note_write", retire, &receipt)
	f.client = namedNoteClient(t, f.env, "codex")
	f.call("project_note_read", q, nil)
	q.ID = ""
	f.call("project_note_read", q, &page)
	if len(page.Entries) != 1 || page.Entries[0].ID == id {
		t.Fatal(page)
	}
}

func TestProjectNoteEditChangesOnlyMatchedText(t *testing.T) {
	f := newTaskFixture(t)
	a := f.project("Fasterus")
	f.client = namedNoteClient(t, f.env, "aluna")
	var receipt model.ProjectNoteReceipt
	var page model.ProjectNotePage
	q := model.ProjectNoteLookup{SpaceID: "personal", ContextID: a}
	f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "draft", Action: "draft", Topic: "Research", Title: "Source note", Body: "alpha beta gamma"}, &receipt)
	id := receipt.ID
	// The second edit matches text inserted by the first.
	edit := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "edit", Action: "edit", ID: id, ExpectedRevision: 1,
		Edits: []model.ProjectNoteEdit{{Old: "beta", New: "beta delta"}, {Old: "delta", New: "omega"}}}
	f.call("project_note_write", edit, &receipt)
	if receipt.Revision != 2 {
		t.Fatal(receipt)
	}
	f.call("project_note_write", edit, &receipt)
	if !receipt.Replayed || receipt.Revision != 2 {
		t.Fatal(receipt)
	}
	q.ID = id
	f.call("project_note_read", q, &page)
	if page.Note.Body != "alpha beta omega gamma" || page.Note.Title != "Source note" || page.Note.Revision != 2 {
		t.Fatal(page.Note)
	}
	// A missing old and a repeated old each fail, and the earlier valid edit is not saved.
	missing := edit
	missing.RequestID, missing.ExpectedRevision = "missing", 2
	missing.Edits = []model.ProjectNoteEdit{{Old: "alpha", New: "ALPHA"}, {Old: "missing", New: "x"}}
	f.call("project_note_write", missing, nil)
	repeated := missing
	repeated.RequestID, repeated.Edits = "repeated", []model.ProjectNoteEdit{{Old: "alpha", New: "ALPHA"}, {Old: "a", New: "A"}}
	f.call("project_note_write", repeated, nil)
	f.call("project_note_read", q, &page)
	if page.Note.Body != "alpha beta omega gamma" || page.Note.Revision != 2 {
		t.Fatal(page.Note)
	}
	// Adjacent items share a newline, so the old text occurs twice in overlapping positions.
	f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "plan", Action: "draft", Topic: "Research", Title: "Plan", Body: "Plan:\n- TODO\n- TODO\n"}, &receipt)
	overlap := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "overlap", Action: "edit", ID: receipt.ID, ExpectedRevision: 1,
		Edits: []model.ProjectNoteEdit{{Old: "\n- TODO\n", New: "\n- DONE\n"}}}
	f.call("project_note_write", overlap, nil)
	q.ID = receipt.ID
	f.call("project_note_read", q, &page)
	if page.Note.Body != "Plan:\n- TODO\n- TODO\n" || page.Note.Revision != 1 {
		t.Fatal(page.Note)
	}
	// Editing a published card keeps its state and quotation.
	pub := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "publish", Action: "publish", Topic: "Research", Title: "Cited", Body: "claim one", Citations: []model.NoteCitation{f.citation}}
	f.call("project_note_write", pub, &receipt)
	f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "edit-published", Action: "edit", ID: receipt.ID, ExpectedRevision: 1,
		Edits: []model.ProjectNoteEdit{{Old: "claim one", New: "claim two"}}}, &receipt)
	q.ID = receipt.ID
	f.call("project_note_read", q, &page)
	if page.Note.State != "published" || page.Note.Body != "claim two" || len(page.Note.Sources) != 1 || page.Note.Sources[0].Quote != f.citation.Quote {
		t.Fatal(page.Note)
	}
}

func TestProjectNoteWriterRaceAndQuoteAccess(t *testing.T) {
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "agent:codex" && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(gate))
	project := f.project("Work")
	var matches model.SearchPage
	f.call("source_search", map[string]string{"space_id": "personal", "text": "погоду"}, &matches)
	var around model.SourcePage
	f.call("source_around", model.SourceAroundRequest{Ref: matches.Results[0].Ref}, &around)
	var p model.SourceText
	for _, msg := range around.Items {
		if msg.Ref == matches.Results[0].Ref {
			p = msg.Parts[0]
			break
		}
	}
	if p.Ref.EventID == "" {
		t.Fatal("assistant anchor missing")
	}

	w := model.ProjectNoteWrite{SpaceID: "personal", ContextID: project, RequestID: "publish", Action: "publish", SessionID: "s", Topic: "Research", Title: "Answer", Body: "Author's conclusion", Citations: []model.NoteCitation{{Span: p.Ref, Quote: p.Text}}}
	f.client = namedNoteClient(t, f.env, "aluna")
	var receipt model.ProjectNoteReceipt
	f.call("project_note_write", w, &receipt)
	q := model.ProjectNoteLookup{SpaceID: w.SpaceID, ContextID: project, ID: receipt.ID}
	var page model.ProjectNotePage
	f.call("project_note_read", q, &page)
	if page.Note.Author != "agent:aluna" || page.Note.Sources[0].Role != "assistant" {
		t.Fatal(page)
	}
	f.client = namedNoteClient(t, f.env, "codex")
	f.call("project_note_read", q, &page)
	if len(page.Note.Sources) != 1 || !page.Note.Sources[0].Unavailable || page.Note.Sources[0].Quote != "" {
		t.Fatal(page)
	}
	w.RequestID = "forbidden"
	f.call("project_note_write", w, nil)
	w.ID, w.ExpectedRevision = q.ID, 1
	results := make(chan error, 2)
	for _, id := range []string{"edit-from-a", "edit-from-b"} {
		edit := w
		edit.RequestID, edit.SessionID = id, id
		go func() {
			_, err := f.svc.WriteProjectNote(t.Context(), model.Auth{Principal: "agent:aluna", Spaces: []string{"personal"}, Writable: true}, edit)
			results <- err
		}()
	}
	var success, conflict int
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if errors.Is(err, model.ErrConflict) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatal(success, conflict)
	}
}

func TestProjectNoteArchiveRestoreAndNewestFirst(t *testing.T) {
	f := newTaskFixture(t)
	a := f.project("Fasterus")
	f.client = namedNoteClient(t, f.env, "aluna")
	var receipt model.ProjectNoteReceipt
	var page model.ProjectNotePage
	q := model.ProjectNoteLookup{SpaceID: "personal", ContextID: a, Retired: true}
	draft := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "draft", Action: "draft", Topic: "Research", Title: "Parked", Body: "kept text"}
	f.call("project_note_write", draft, &receipt)
	id := receipt.ID
	retire := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "retire", Action: "retire", ID: id, ExpectedRevision: 1}
	f.call("project_note_write", retire, &receipt)
	f.call("project_note_read", q, &page)
	if len(page.Entries) != 1 || page.Entries[0].ID != id || page.Entries[0].Title != "Parked" || page.Entries[0].Topic != "Research" {
		t.Fatal(page)
	}
	q = model.ProjectNoteLookup{SpaceID: "personal", ID: id}
	f.call("project_note_read", q, &page)
	if page.Note.State != "retired" || page.Note.Body != "kept text" || page.Note.Revision != 2 {
		t.Fatal(page.Note)
	}
	edit := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "edit-archived", Action: "edit", ID: id, ExpectedRevision: 2,
		Edits: []model.ProjectNoteEdit{{Old: "kept", New: "lost"}}}
	f.call("project_note_write", edit, nil)
	restore := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "restore", Action: "restore", ID: id, ExpectedRevision: 2}
	f.call("project_note_write", restore, &receipt)
	if receipt.Revision != 3 {
		t.Fatal(receipt)
	}
	restore.RequestID, restore.ExpectedRevision = "restore-again", 3
	f.call("project_note_write", restore, nil)
	q = model.ProjectNoteLookup{SpaceID: "personal", ContextID: a, Retired: true}
	f.call("project_note_read", q, &page)
	if len(page.Entries) != 0 {
		t.Fatal(page)
	}
	q = model.ProjectNoteLookup{SpaceID: "personal", ID: id}
	f.call("project_note_read", q, &page)
	if page.Note.State != "draft" || page.Note.Body != "kept text" || page.Note.Title != "Parked" || page.Note.Topic != "Research" || page.Note.Revision != 3 {
		t.Fatal(page.Note)
	}

	// A published card comes back published, with its quotation.
	pub := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "publish", Action: "publish", Topic: "Research", Title: "Cited", Body: "claim", Citations: []model.NoteCitation{f.citation}}
	f.call("project_note_write", pub, &receipt)
	pid := receipt.ID
	f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "retire-cited", Action: "retire", ID: pid, ExpectedRevision: 1}, &receipt)
	f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "restore-cited", Action: "restore", ID: pid, ExpectedRevision: 2}, &receipt)
	f.call("project_note_read", model.ProjectNoteLookup{SpaceID: "personal", ID: pid}, &page)
	if page.Note.State != "published" || page.Note.Body != "claim" || len(page.Note.Sources) != 1 || page.Note.Sources[0].Quote != f.citation.Quote {
		t.Fatal(page.Note)
	}

	// Drafts list newest first; editing the first moves it to the top. One entry per page.
	var ids []string
	for _, name := range []string{"first", "second", "third"} {
		f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "order-" + name, Action: "draft", Topic: "Order", Title: name, Body: name}, &receipt)
		ids = append(ids, receipt.ID)
	}
	f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "one", RequestID: "order-edit", Action: "edit", ID: ids[0], ExpectedRevision: 1,
		Edits: []model.ProjectNoteEdit{{Old: "first", New: "1st"}}}, &receipt)
	var got []string
	list := model.ProjectNoteLookup{SpaceID: "personal", ContextID: a, Drafts: true, Limit: 1}
	for {
		f.call("project_note_read", list, &page)
		for _, e := range page.Entries {
			got = append(got, e.ID)
		}
		if page.Next == "" {
			break
		}
		list.AfterID = page.Next
	}
	// id is the restored draft from above.
	want := []string{ids[0], ids[2], ids[1], id}
	if !slices.Equal(got, want) {
		t.Fatal(got, want)
	}
}
