package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func (s *Store) ReadMemo(ctx context.Context, auth model.Auth, r model.MemoRequest) (model.MemoResult, error) {
	var out model.MemoResult
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	err := s.readerSnapshot(ctx, func(tx querier) error {
		auth, err := s.openAreas(ctx, tx, auth, r.SpaceID)
		if err != nil {
			return err
		}
		if r.View != "outline" {
			out.Global, err = s.memoSection(ctx, tx, auth, r.SpaceID, "", r.Budget, true)
			if err != nil {
				return err
			}
		}
		if r.ContextID == "" && r.ContextName == "" && r.Path == nil {
			return nil
		}
		var v *areaView
		if r.View != "" || r.Path != nil {
			g, err := readAreaGraph(ctx, tx, r.SpaceID)
			if err != nil {
				return err
			}
			v, err = s.viewAreas(ctx, g, auth, r.SpaceID)
			if err != nil {
				return err
			}
		}
		id := ""
		switch {
		case r.Path != nil:
			id, err = v.follow(ctx, *r.Path)
		case r.ContextID != "":
			id, err = s.authorizedOwnerContext(ctx, tx, auth, r.SpaceID, r.ContextID, policy.MemoryHistory)
		default:
			id, err = s.memoIDByName(ctx, tx, auth, r.SpaceID, r.ContextName)
		}
		if err != nil {
			return err
		}
		if id == "" {
			if r.View != "" || r.Path != nil {
				return model.ErrNotFound
			}
			return nil // Legacy name lookup includes the global memo on a miss.
		}
		if r.View != "outline" {
			section, err := s.memoSection(ctx, tx, auth, r.SpaceID, id, r.Budget, true)
			if err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, "SELECT name FROM owner_contexts WHERE space_id=? AND id=?", r.SpaceID, id).Scan(&section.Name); err != nil {
				return err
			}
			out.Context = &section
		}
		if r.View != "" {
			return s.readMemoOutline(ctx, tx, auth, r, v, id, &out)
		}
		return nil
	})
	if err != nil {
		return model.MemoResult{}, err
	}
	return out, nil
}

func (s *Store) memoIDByName(ctx context.Context, tx querier, auth model.Auth, space, name string) (string, error) {
	var id string
	err := graphRows(ctx, tx, "SELECT context_id FROM owner_context_names WHERE space_id=? AND normalized=?", []any{space, model.NormalizeContextName(name)}, func(row *sql.Rows) error {
		var candidate string
		if err := row.Scan(&candidate); err != nil {
			return err
		}
		err := s.authorizeArea(ctx, auth, space, policy.MemoryHistory, candidate)
		if errors.Is(err, model.ErrDenied) {
			return nil
		}
		if err != nil {
			return err
		}
		if id != "" {
			return model.ErrAmbiguousArea
		}
		id = candidate
		return nil
	})
	return id, err
}

func (s *ReadStore) ReadMemo(ctx context.Context, auth model.Auth, r model.MemoRequest) (model.MemoResult, error) {
	return s.st.ReadMemo(ctx, auth, r)
}

// Read heads and their visible evidence in the same transaction as the window or write receipt.
func (s *Store) memoSection(ctx context.Context, tx querier, auth model.Auth, space, project string, budget int, includeEntries bool) (model.MemoSection, error) {
	if budget == 0 {
		budget = model.DefaultPinBudget
	}
	section := model.MemoSection{ContextID: project, Budget: budget, Entries: []model.MemoEntry{}}
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.current_revision FROM memo_pins p
 JOIN beliefs b ON b.id=p.belief_id
 LEFT JOIN context_notes n ON n.belief_id=b.id LEFT JOIN owner_contexts c ON c.id=n.context_id
 WHERE p.space_id=? AND b.quarantined=0 AND coalesce(c.merged_into,c.id,'')=?`, space, project)
	if err != nil {
		return section, err
	}
	defer rows.Close()
	var heads []noteHead
	for rows.Next() {
		h := noteHead{ref: model.MemoryRef{Kind: model.RefBelief}, project: project}
		if err = rows.Scan(&h.ref.ID, &h.ref.Revision); err != nil {
			return section, err
		}
		heads = append(heads, h)
	}
	if err = rows.Err(); err != nil {
		return section, err
	}
	for _, h := range heads {
		b, err := s.visibleNote(ctx, tx, auth, space, h)
		if err != nil {
			return section, err
		}
		if b == nil {
			continue
		}
		tokens := (utf8.RuneCountInString(b.Statement) + 2) / 3
		section.Tokens += tokens
		if includeEntries {
			section.Entries = append(section.Entries, model.MemoEntry{Ref: h.ref, Kind: b.RecordKind, Statement: b.Statement, Source: *b.Evidence[0].Span, UpdatedAt: b.RecordedAt, Tokens: tokens})
		}
	}
	slices.SortFunc(section.Entries, func(a, b model.MemoEntry) int {
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.Ref.ID, b.Ref.ID)
	})
	return section, nil
}

func noteHomeContext(ctx context.Context, q querier, beliefID string) (string, error) {
	var project string
	err := q.QueryRowContext(ctx, `SELECT coalesce(o.merged_into,o.id) FROM context_notes n
		JOIN owner_contexts o ON o.id=n.context_id WHERE n.belief_id=?`, beliefID).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return project, err
}

func (s *Store) pinUsage(ctx context.Context, tx querier, auth model.Auth, r model.AgentNoteWrite, beliefID string) (*model.PinUsage, error) {
	project, err := noteHomeContext(ctx, tx, beliefID)
	if err != nil {
		return nil, err
	}
	scope := "global"
	if project != "" {
		scope = "context"
	}
	sec, err := s.memoSection(ctx, tx, auth, r.SpaceID, project, r.PinBudget, false)
	if err != nil {
		return nil, err
	}
	usage := &model.PinUsage{Scope: scope, Tokens: sec.Tokens, Budget: sec.Budget, OverBudget: sec.Tokens > sec.Budget}
	if usage.OverBudget {
		usage.Hint = "Compress it before adding anything new: merge similar notes, shorten the wording, unpin what isn't needed in every window (the note stays in memory and search finds it), archive what is out of date."
	}
	return usage, nil
}

// OwnerTurnSpan resolves the same journal address and exact quote used by task history.
func (s *Store) OwnerTurnSpan(ctx context.Context, auth model.Auth, j model.TaskJournalSource, quote string) (model.SpanRef, error) {
	var span model.SpanRef
	err := s.readerSnapshot(ctx, func(q querier) error {
		wc := wctx{s: s, auth: auth, tx: q, space: j.Conversation.SpaceID}
		t := model.TaskTransitionWrite{Source: model.TaskSourceChoice{Kind: model.TaskSourceOwnerTurn, Quote: quote}, Journal: &j}
		source, _, state, err := wc.prepareTaskSource(ctx, &t, auth.Principal)
		if err != nil {
			return err
		}
		if state == model.TaskSourcePending {
			return model.ErrPinSourcePending
		}
		if state != model.TaskSourceVerified || source.Span == nil {
			return model.ErrPinSourceQuote
		}
		span = *source.Span
		return nil
	})
	return span, err
}
