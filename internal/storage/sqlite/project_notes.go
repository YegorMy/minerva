package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func isNamedWriter(auth model.Auth) bool {
	name, ok := strings.CutPrefix(auth.Principal, "agent:")
	return ok && model.ValidAgentName(name)
}

// A citation always resolves against its original imported revision. Recheck the
// current access of the event before reading any text or exposing coordinates.
func (s *Store) projectQuote(ctx context.Context, q querier, auth model.Auth, space string, span model.SpanRef) (model.ProjectNoteSource, error) {
	var out model.ProjectNoteSource
	info, err := eventStateQ(ctx, q, span.EventID)
	if errors.Is(err, sql.ErrNoRows) {
		return out, model.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if info.space != space {
		return out, model.ErrDenied
	}
	if err = s.authorize(ctx, auth, space, policy.SourceRead, span.EventID); err != nil {
		return out, err
	}
	if info.deleted {
		return out, model.ErrDeleted
	}
	var raw []byte
	err = q.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", span.EventID, span.Revision).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, model.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	var event model.Event
	if err = json.Unmarshal(raw, &event); err != nil {
		return out, err
	}
	if event.Role != "user" && event.Role != "assistant" {
		return out, model.InvalidField("cite an imported user or assistant message")
	}
	quote, err := span.Extract(event.Parts)
	if errors.Is(err, model.ErrInvalid) {
		return out, model.InvalidField("use the cited revision's part_index and UTF-8 byte offsets within that part, and its matching part_sha256 when supplied")
	}
	return model.ProjectNoteSource{Span: &span, Quote: quote, Role: event.Role}, err
}

func (s *Store) WriteProjectNote(ctx context.Context, auth model.Auth, r model.ProjectNoteWrite) (model.ProjectNoteReceipt, error) {
	var out model.ProjectNoteReceipt
	if !isNamedWriter(auth) {
		return out, model.ErrNamedAgent
	}
	if err := r.Validate(); err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return out, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	project, err := s.authorizedOwnerContext(ctx, tx, auth, r.SpaceID, r.ContextID, policy.MemoryWrite)
	if err != nil {
		return out, err
	}
	digest, err := schemeDigest("project_note_v1", r)
	if err != nil {
		return out, err
	}
	var prior, space, home string
	err = tx.QueryRowContext(ctx, `SELECT n.id,v.revision,v.digest,n.space_id,n.context_id
        FROM project_note_revisions v JOIN project_notes n ON n.id=v.note_id
        WHERE v.author=? AND v.request_id=?`, auth.Principal, r.RequestID).Scan(&out.ID, &out.Revision, &prior, &space, &home)
	if err == nil {
		if prior != digest || space != r.SpaceID {
			return model.ProjectNoteReceipt{}, model.ErrConflict
		}
		if _, err = s.authorizedOwnerContext(ctx, tx, auth, space, home, policy.MemoryHistory); err != nil {
			return model.ProjectNoteReceipt{}, err
		}
		out.Replayed = true
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	out.ID, out.Revision = r.ID, r.ExpectedRevision+1
	var oldState, oldTopic, oldTitle, oldBody, oldSources string
	if r.ID != "" {
		var head int64
		err = tx.QueryRowContext(ctx, `SELECT n.head,v.state,v.topic,v.title,v.body,v.sources FROM project_notes n JOIN project_note_revisions v
            ON v.note_id=n.id AND v.revision=n.head WHERE n.id=? AND n.space_id=? AND n.context_id=? AND n.author=?`, r.ID, r.SpaceID, project, auth.Principal).Scan(&head, &oldState, &oldTopic, &oldTitle, &oldBody, &oldSources)
		if errors.Is(err, sql.ErrNoRows) {
			return out, model.ErrDenied
		}
		if err != nil {
			return out, err
		}
		// Only restore may write over an archived note, and restore may not write over a live one.
		retired := oldState == "retired"
		if head != r.ExpectedRevision || retired != (r.Action == "restore") || (oldState == "published" && r.Action == "draft") {
			return out, model.ErrConflict
		}
		if r.Action == "restore" {
			// The version before the archive holds the text to bring back.
			err = tx.QueryRowContext(ctx, "SELECT state,topic,title,body,sources FROM project_note_revisions WHERE note_id=? AND revision=?", r.ID, head-1).Scan(&oldState, &oldTopic, &oldTitle, &oldBody, &oldSources)
			if err != nil {
				return out, err
			}
		}
	}
	state := "draft"
	topic, title, body := r.Topic, r.Title, r.Body
	var refs []model.SpanRef
	if r.Action == "publish" {
		state = "published"
		for _, c := range r.Citations {
			resolved, e := s.projectQuote(ctx, tx, auth, r.SpaceID, c.Span)
			if e != nil {
				return out, e
			}
			if resolved.Quote != c.Quote {
				return out, model.ErrProjectNoteQuote
			}
			refs = append(refs, c.Span)
		}
	} else if r.Action == "retire" {
		state = "retired"
		topic, title, body = oldTopic, oldTitle, oldBody
	} else if r.Action == "restore" {
		state, topic, title, body = oldState, oldTopic, oldTitle, oldBody
	} else if r.Action == "edit" {
		state = oldState
		if topic == "" {
			topic = oldTopic
		}
		if title == "" {
			title = oldTitle
		}
		if body, err = model.ApplyProjectNoteEdits(oldBody, r.Edits); err != nil {
			return out, err
		}
		if err = model.CheckProjectNoteBody(body); err != nil {
			return out, err
		}
	}
	sources := oldSources
	if r.Action == "draft" || r.Action == "publish" {
		raw, err := json.Marshal(refs)
		if err != nil {
			return out, err
		}
		sources = string(raw)
	}
	if r.ID == "" {
		out.ID = app.NewID("pnote")
		c := wctx{s: s, tx: tx, auth: auth, space: r.SpaceID}
		if err = c.firstPlacement(ctx, "project_note", out.ID, project, r.PlacementSource); err != nil {
			return model.ProjectNoteReceipt{}, err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO project_notes(id,space_id,context_id,author,head) VALUES(?,?,?,?,?)", out.ID, r.SpaceID, project, auth.Principal, out.Revision)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE project_notes SET head=? WHERE id=? AND head=?", out.Revision, out.ID, r.ExpectedRevision)
	}
	if err != nil {
		return out, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO project_note_revisions(note_id,revision,author,session_id,request_id,digest,state,topic,title,body,sources,recorded_at)
        VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, out.ID, out.Revision, auth.Principal, r.SessionID, r.RequestID, digest, state, topic, title, body, sources, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}

const projectEntryFields = "n.id,n.context_id,v.revision,n.author,v.state,v.topic,v.title,v.recorded_at"
const projectHeads = " FROM project_notes n JOIN project_note_revisions v ON v.note_id=n.id AND v.revision=n.head "

func entryFields(e *model.ProjectNoteEntry) []any {
	return []any{&e.ID, &e.ContextID, &e.Revision, &e.Author, &e.State, &e.Topic, &e.Title, &e.RecordedAt}
}

func (s *Store) ReadProjectNotes(ctx context.Context, auth model.Auth, r model.ProjectNoteLookup) (model.ProjectNotePage, error) {
	var out model.ProjectNotePage
	if err := r.Validate(); err != nil {
		return out, err
	}
	if (r.Drafts || r.Retired) && !isNamedWriter(auth) {
		return out, model.ErrNamedAgent
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if auth.Areas != nil && r.Revision != 0 {
		return out, model.ErrDenied // an older revision may hold text since removed
	}
	auth, err = s.openAreas(ctx, tx, auth, r.SpaceID)
	if err != nil {
		return out, err
	}
	if r.ContextID == "" {
		if err = s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, r.ID); err != nil {
			return out, err
		}
		err = tx.QueryRowContext(ctx, "SELECT n.context_id"+projectHeads+" WHERE n.space_id=? AND n.id=? AND (n.author=? OR v.state='published')", r.SpaceID, r.ID, auth.Principal).Scan(&r.ContextID)
		if errors.Is(err, sql.ErrNoRows) {
			return out, model.ErrNotFound
		}
		if err != nil {
			return out, err
		}
	}
	project, err := s.authorizedOwnerContext(ctx, tx, auth, r.SpaceID, r.ContextID, policy.MemoryHistory)
	if err != nil {
		return out, err
	}
	if r.ID != "" {
		return s.openProjectNote(ctx, tx, auth, r, project)
	}
	return listProjectNotes(ctx, tx, auth, r, project)
}

func (s *Store) openProjectNote(ctx context.Context, tx *sql.Tx, auth model.Auth, r model.ProjectNoteLookup, project string) (model.ProjectNotePage, error) {
	var out model.ProjectNotePage
	n := model.ProjectNote{}
	var body []byte
	err := tx.QueryRowContext(ctx, `SELECT `+projectEntryFields+`,v.body,v.sources
            FROM project_notes n JOIN project_note_revisions head ON head.note_id=n.id AND head.revision=n.head
            JOIN project_note_revisions v ON v.note_id=n.id AND v.revision=coalesce(nullif(?,0),n.head)
            WHERE n.space_id=? AND n.context_id=? AND n.id=? AND (n.author=? OR (head.state='published' AND v.state='published'))`,
		r.Revision, r.SpaceID, project, r.ID, auth.Principal).Scan(append(entryFields(&n.ProjectNoteEntry), &n.Body, &body)...)
	if errors.Is(err, sql.ErrNoRows) {
		return out, model.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	var refs []model.SpanRef
	if err = json.Unmarshal(body, &refs); err != nil {
		return out, err
	}
	for _, ref := range refs {
		src, e := s.projectQuote(ctx, tx, auth, r.SpaceID, ref)
		if errors.Is(e, model.ErrDenied) || errors.Is(e, model.ErrNotFound) || errors.Is(e, model.ErrDeleted) {
			src = model.ProjectNoteSource{Unavailable: true}
		} else if e != nil {
			return out, e
		}
		n.Sources = append(n.Sources, src)
	}
	out.Note = &n
	return out, nil
}

func listProjectNotes(ctx context.Context, tx *sql.Tx, auth model.Auth, r model.ProjectNoteLookup, project string) (model.ProjectNotePage, error) {
	var out model.ProjectNotePage
	from := projectHeads + " WHERE n.space_id=? AND n.context_id=?"
	args := []any{r.SpaceID, project}
	switch {
	case r.Drafts:
		from += " AND v.state='draft' AND n.author=?"
		args = append(args, auth.Principal)
	case r.Retired:
		from += " AND v.state='retired' AND n.author=?"
		args = append(args, auth.Principal)
	default:
		from += " AND v.state='published'"
	}
	if r.Author != "" {
		from += " AND n.author=?"
		args = append(args, "agent:"+r.Author)
	}
	if r.Topic != "" {
		from += " AND v.topic=?"
		args = append(args, r.Topic)
	}
	sections, err := tx.QueryContext(ctx, "SELECT v.topic,count(*)"+from+" GROUP BY v.topic ORDER BY v.topic", args...)
	if err != nil {
		return out, err
	}
	defer sections.Close()
	for sections.Next() {
		var section model.ProjectNoteSection
		if err = sections.Scan(&section.Topic, &section.Count); err != nil {
			return out, err
		}
		out.Sections = append(out.Sections, section)
	}
	if err = sections.Err(); err != nil {
		return out, err
	}
	if r.Limit == 0 {
		r.Limit = 50
	}
	// Newest first. after_id is the last entry of the previous page, compared by its current version.
	rowsSQL, rowArgs := "SELECT "+projectEntryFields+from, args
	if r.AfterID != "" {
		rowsSQL += " AND (v.recorded_at,n.id)<(SELECT a.recorded_at,b.id FROM project_notes b JOIN project_note_revisions a ON a.note_id=b.id AND a.revision=b.head WHERE b.id=?)"
		rowArgs = append(rowArgs, r.AfterID)
	}
	rows, err := tx.QueryContext(ctx, rowsSQL+" ORDER BY v.recorded_at DESC, n.id DESC LIMIT ?", append(rowArgs, r.Limit+1)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.Entries) == r.Limit {
			out.Next = out.Entries[r.Limit-1].ID
			break
		}
		var e model.ProjectNoteEntry
		if err = rows.Scan(entryFields(&e)...); err != nil {
			return out, err
		}
		out.Entries = append(out.Entries, e)
	}
	return out, rows.Err()
}

func (s *ReadStore) ReadProjectNotes(ctx context.Context, auth model.Auth, r model.ProjectNoteLookup) (model.ProjectNotePage, error) {
	return s.st.ReadProjectNotes(ctx, auth, r)
}
