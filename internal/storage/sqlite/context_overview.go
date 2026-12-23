package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func (s *Store) ContextOverview(ctx context.Context, auth model.Auth, r model.ContextOverviewRequest) (model.ContextOverview, error) {
	out := model.ContextOverview{Status: "ok", Contexts: []model.ContextSection{}}
	loc := time.Local
	if r.TimeZone != "" {
		var err error
		loc, err = time.LoadLocation(r.TimeZone)
		if err != nil {
			return out, model.ErrReadTimeZone
		}
	}
	if r.TagID != "" && (r.ContextID == "" && r.Name == "" || r.ConversationID != "" || r.Evidence != nil || r.Provider != "" || r.Origin != "" || r.SessionID != "" || r.Directory != "") {
		return out, model.ErrOverviewTag
	}
	if r.Limit < 0 || r.Limit > model.MaxContextOverviewLimit {
		return out, model.ErrOverviewLimit
	}
	if r.SpaceID == "" {
		return out, model.ErrReadSpace
	}
	if r.Limit == 0 {
		r.Limit = 8
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	if auth.Areas != nil && r.ContextID == "" && r.Name == "" {
		return out, model.ErrDenied // conversations and the directory catalog are closed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	auth, err = s.openAreas(ctx, tx, auth, r.SpaceID)
	if err != nil {
		return out, err
	}
	var ids []string
	if r.Name != "" || r.ContextID != "" {
		if r.ConversationID != "" || r.Evidence != nil {
			return out, model.ErrOverviewSelector
		}
		m, err := s.findContexts(ctx, tx, auth, model.ContextLookup{SpaceID: r.SpaceID, ID: r.ContextID, Name: r.Name, Limit: r.Limit})
		if err != nil {
			return out, err
		}
		if m.Exact == nil {
			out.Status = "no_exact_context"
			for _, cand := range m.Candidates {
				out.Candidates = append(out.Candidates, cand.Name)
			}
			return out, nil
		}
		ids = append(ids, m.Exact.ID)
	} else {
		m, err := s.findMarks(ctx, tx, auth, model.MarkLookup{SpaceID: r.SpaceID, ConversationID: r.ConversationID, Evidence: r.Evidence})
		if err != nil {
			return out, err
		}
		out.ConversationID = m.ConversationID
		out.Status = m.Status
		for _, mark := range m.Marks {
			if !slices.Contains(ids, mark.ContextID) {
				ids = append(ids, mark.ContextID)
			}
		}
		if len(ids) == 0 && r.Directory != "" {
			out.Candidates, err = s.directoryContextNames(ctx, tx, auth, r)
			if err != nil {
				return out, err
			}
		}
	}
	today := time.Now().In(loc).Format(time.DateOnly)
	for _, id := range ids {
		label, err := ownerContextInfo(ctx, tx, r.SpaceID, id)
		if err != nil {
			return out, err
		}
		section := model.ContextSection{Context: label, OpenTasks: []model.ContextNotePointer{}, OverdueTasks: []model.ContextNotePointer{}, Decisions: []model.ContextNotePointer{}}
		if err = s.fillContextNotes(ctx, tx, auth, r, id, today, &section); err != nil {
			return out, err
		}
		out.Contexts = append(out.Contexts, section)
	}
	return out, nil
}

func (s *Store) directoryContextNames(ctx context.Context, tx *sql.Tx, auth model.Auth, r model.ContextOverviewRequest) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.name,m.event_id,m.conversation_id FROM owner_context_marks m
	JOIN owner_contexts c ON c.id=m.context_id JOIN owner_contexts o ON o.id=coalesce(c.merged_into,c.id)
	JOIN conversation_workspace w ON w.conversation_id=m.conversation_id
	JOIN conversations v ON v.id=m.conversation_id AND v.deleted=0 JOIN events e ON e.id=m.event_id AND e.deleted=0
	JOIN event_revisions er ON er.event_id=e.id AND er.revision=m.event_revision
	WHERE m.space_id=? AND m.active=1 AND m.scope='conversation' AND w.workspace->>'$.cwd'=? AND `+markIsHead+`
	AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id) ORDER BY o.name,o.id`, r.SpaceID, r.Directory)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var id, name, event, conv string
		if err = rows.Scan(&id, &name, &event, &conv); err != nil {
			return nil, err
		}
		if !slices.Contains(names, name) && s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, id) == nil && s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, event) == nil && s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, conv) == nil {
			names = append(names, name)
			if len(names) == r.Limit {
				break
			}
		}
	}
	return names, rows.Err()
}

func (s *Store) fillContextNotes(ctx context.Context, tx *sql.Tx, auth model.Auth, r model.ContextOverviewRequest, id, today string, section *model.ContextSection) error {
	where := " AND project.id=?"
	args := []any{id}
	if r.TagID != "" {
		tagID, err := canonicalTaskTag(ctx, tx, r.SpaceID, r.TagID)
		if err != nil {
			return err
		}
		tags, err := s.readTaskTags(ctx, tx, auth, r.SpaceID, "", []string{tagID}, "")
		if err != nil || len(tags) == 0 {
			return err
		}
		where += " AND EXISTS(SELECT 1 FROM current_task_tags mt WHERE mt.item_id=b.id AND mt.local_id=?)"
		args = append(args, tagID)
	}
	heads, err := activeNoteHeads(ctx, tx, r.SpaceID, where, args...)
	if err != nil {
		return err
	}
	for _, h := range heads {
		note, err := s.visibleNote(ctx, tx, auth, r.SpaceID, h)
		if err != nil {
			return err
		}
		if note == nil {
			continue
		}
		bucket := &section.Notes
		switch {
		case model.TaskKind(note.RecordKind):
			bucket = &section.OpenTasks
			if note.Note.Due != "" && note.Note.Due < today {
				bucket = &section.OverdueTasks
			}
		case note.RecordKind == model.RecordDecision:
			bucket = &section.Decisions
		}
		if len(*bucket) >= r.Limit {
			section.HasMore = true
			continue
		}
		pointer, err := s.notePointer(ctx, tx, auth, r.SpaceID, h, note)
		if err != nil {
			return err
		}
		*bucket = append(*bucket, pointer)
	}
	return nil
}

func (s *ReadStore) ContextOverview(ctx context.Context, auth model.Auth, r model.ContextOverviewRequest) (model.ContextOverview, error) {
	return s.st.ContextOverview(ctx, auth, r)
}
