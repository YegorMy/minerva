package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

type taskJournalRecord struct {
	TurnID string `json:"turn_id"`
	Role   string `json:"role"`
	Kind   string `json:"kind"`
}

func taskJournalEventID(j *model.TaskJournalSource) string {
	key := j.Conversation
	return app.EventID(key.SpaceID, key.Provider, key.Origin, key.ExternalID, j.EventExternalID)
}

func taskSourceEventID(source *model.TaskTransitionSource) string {
	if source.Ref != nil {
		return source.Ref.EventID
	}
	if j := source.Journal; j != nil && j.EventExternalID != "" {
		return taskJournalEventID(j)
	}
	return ""
}

func (r taskJournalRecord) identify(source *model.TaskTransitionSource, writer string) {
	switch r.Role {
	case "owner":
		source.Role, source.Author = "owner", "owner"
	case "aluna":
		source.Role, source.Author = "other_agent", "agent:aluna"
		if writer == source.Author {
			source.Role = "self_agent"
		}
	}
}

// resolveTaskJournalSource pins the revision observed in this transaction.
func resolveTaskJournalSource(ctx context.Context, q querier, source *model.TaskTransitionSource, writer string) (model.TaskSourceState, error) {
	j := source.Journal
	conversationID := taskConversationID(j.Conversation)
	if source.Kind == model.TaskSourceOwnerTurn {
		ref := model.SourceRef{EventID: taskJournalEventID(j)}
		var raw, body []byte
		err := q.QueryRowContext(ctx, `SELECT r.revision,r.raw,r.body FROM events e
			JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
			WHERE e.id=? AND e.conversation_id=? AND e.deleted=0`, ref.EventID, conversationID).Scan(&ref.Revision, &raw, &body)
		if errors.Is(err, sql.ErrNoRows) {
			return model.TaskSourcePending, nil
		}
		if err != nil {
			return "", err
		}
		var row taskJournalRecord
		if json.Unmarshal(raw, &row) != nil || row.TurnID != j.TurnID || row.Role != "owner" || row.Kind != "message" {
			return model.TaskSourceUnconfirmed, nil
		}
		if source.Quote != "" {
			var ev model.Event
			if err := json.Unmarshal(body, &ev); err != nil {
				return "", err
			}
			for i, p := range ev.Parts {
				if start := strings.Index(p.Text, source.Quote); p.Kind == "text" && start >= 0 {
					source.Span = &model.SpanRef{EventID: ref.EventID, Revision: ref.Revision, PartIndex: i, Start: start, End: start + len(source.Quote)}
					break
				}
			}
			if source.Span == nil {
				return model.TaskSourceUnconfirmed, nil
			}
		}
		source.Ref = &ref
		row.identify(source, writer)
		return model.TaskSourceVerified, nil
	}

	// Keep the last complete message before the first end marker for this turn.
	rows, err := q.QueryContext(ctx, `SELECT x.event_id,x.revision,x.ends FROM journal_turn_events x
		JOIN events e ON e.id=x.event_id AND e.current_revision=x.revision AND e.deleted=0
		JOIN session_event_order o ON o.event_id=e.id
		WHERE x.conversation_id=? AND x.turn_id=? ORDER BY o.ordinal`, conversationID, j.TurnID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var last model.SourceRef
	for rows.Next() {
		var ref model.SourceRef
		var ends bool
		if err := rows.Scan(&ref.EventID, &ref.Revision, &ends); err != nil {
			return "", err
		}
		if !ends {
			last = ref
			continue
		}
		if last.EventID == "" {
			return model.TaskSourceUnconfirmed, nil
		}
		source.Ref = &last
		taskJournalRecord{Role: "aluna"}.identify(source, writer)
		return model.TaskSourceVerified, nil
	}
	return model.TaskSourcePending, rows.Err()
}

func reconcileTaskSources(ctx context.Context, q querier, conversations map[string]struct{}) error {
	for conversation := range conversations {
		rows, err := q.QueryContext(ctx, `SELECT task_id,number,author,source FROM task_transitions
			WHERE source_conversation_id=? AND source_state='pending'`, conversation)
		if err != nil {
			return err
		}
		type pending struct {
			task, author string
			number       int64
			source       model.TaskTransitionSource
		}
		var steps []pending
		for rows.Next() {
			var row pending
			var raw []byte
			if err := rows.Scan(&row.task, &row.number, &row.author, &raw); err != nil {
				rows.Close()
				return err
			}
			if err := json.Unmarshal(raw, &row.source); err != nil {
				rows.Close()
				return err
			}
			steps = append(steps, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, p := range steps {
			state, err := resolveTaskJournalSource(ctx, q, &p.source, p.author)
			if err != nil {
				return err
			}
			if state == model.TaskSourcePending {
				continue
			}
			body, err := json.Marshal(p.source)
			if err != nil {
				return err
			}
			if _, err := q.ExecContext(ctx, `UPDATE task_transitions SET source=?,source_event_id=?,source_state=?,source_version=source_version+1
				WHERE task_id=? AND number=? AND source_state='pending'`, string(body), taskSourceEventID(&p.source), state, p.task, p.number); err != nil {
				return err
			}
		}
	}
	return nil
}
