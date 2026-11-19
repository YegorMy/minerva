package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func (s *Store) ContextOverview(ctx context.Context, auth model.Auth, r model.ContextOverviewRequest) (model.ContextOverview, error) {
	out := model.ContextOverview{Status: "ok", Contexts: []model.ContextSection{}}
	loc := time.Local
	if r.TimeZone != "" {
		var err error
		loc, err = time.LoadLocation(r.TimeZone)
		if err != nil {
			return out, model.ErrInvalid
		}
	}
	if r.Limit < 0 || r.Limit > 50 || r.SpaceID == "" {
		return out, model.ErrInvalid
	}
	if r.Limit == 0 {
		r.Limit = 8
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var ids []string
	if r.Name != "" || r.ContextID != "" {
		if r.ConversationID != "" || r.Evidence != nil {
			return out, model.ErrInvalid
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
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.current_revision FROM context_notes n
	JOIN owner_contexts c ON c.id=n.context_id JOIN beliefs b ON b.id=n.belief_id
	JOIN belief_revisions br ON br.belief_id=b.id AND br.revision=b.current_revision
	WHERE n.space_id=? AND coalesce(c.merged_into,c.id)=? AND b.quarantined=0 AND br.status='active'
	ORDER BY br.recorded_at DESC,b.id`, r.SpaceID, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var refs []model.MemoryRef
	for rows.Next() {
		ref := model.MemoryRef{Kind: model.RefBelief}
		if err = rows.Scan(&ref.ID, &ref.Revision); err != nil {
			return err
		}
		refs = append(refs, ref)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, ref := range refs {
		a, err := s.assess(ctx, tx, auth, ref, r.SpaceID)
		if errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrDeleted) || errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if a.fresh != model.FreshnessCurrent {
			continue
		}
		var raw []byte
		if err = tx.QueryRowContext(ctx, "SELECT body FROM belief_revisions WHERE belief_id=? AND revision=?", ref.ID, ref.Revision).Scan(&raw); err != nil {
			return err
		}
		var b model.Belief
		if err = json.Unmarshal(raw, &b); err != nil {
			return err
		}
		if b.Note == nil || len(b.Evidence) == 0 || b.Evidence[0].Span == nil {
			continue
		}
		bucket := &section.Notes
		switch {
		case model.TaskKind(b.RecordKind):
			bucket = &section.OpenTasks
			if b.Note.Due != "" && b.Note.Due < today {
				bucket = &section.OverdueTasks
			}
		case b.RecordKind == model.RecordDecision:
			bucket = &section.Decisions
		}
		if len(*bucket) >= r.Limit {
			section.HasMore = true
			continue
		}
		*bucket = append(*bucket, model.ContextNotePointer{Ref: ref, Kind: b.RecordKind, Statement: b.Statement, Assignee: b.Note.Assignee, Due: b.Note.Due, Source: *b.Evidence[0].Span})
	}
	return nil
}

func (s *ReadStore) ContextOverview(ctx context.Context, auth model.Auth, r model.ContextOverviewRequest) (model.ContextOverview, error) {
	return s.st.ContextOverview(ctx, auth, r)
}
