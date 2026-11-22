package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
)

type taskJournalRecord struct {
	TurnID string `json:"turn_id"`
	Role   string `json:"role"`
	Kind   string `json:"kind"`
	Data   struct {
		Partial bool `json:"partial"`
	} `json:"data"`
}

func (r taskJournalRecord) endsTurn() bool {
	return r.Role == "system" && (r.Kind == "turn_completed" || r.Kind == "turn_interrupted" || r.Kind == "turn_failed")
}

func (r taskJournalRecord) assistantMessage() bool {
	return r.Role == "aluna" && r.Kind == "message" && !r.Data.Partial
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
	rows, err := q.QueryContext(ctx, `SELECT e.id,r.revision,r.raw FROM session_event_order o
		JOIN events e ON e.id=o.event_id JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
		WHERE o.conversation_id=? AND e.deleted=0 AND
		(CASE WHEN json_valid(CAST(r.raw AS TEXT)) THEN CAST(r.raw AS TEXT) ELSE '{}' END)->>'$.turn_id'=?
		ORDER BY o.ordinal`, conversationID, j.TurnID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var last model.SourceRef
	for rows.Next() {
		var ref model.SourceRef
		var raw []byte
		if err := rows.Scan(&ref.EventID, &ref.Revision, &raw); err != nil {
			return "", err
		}
		var row taskJournalRecord
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		switch {
		case row.endsTurn():
			if last.EventID == "" {
				return model.TaskSourceUnconfirmed, nil
			}
			source.Ref = &last
			taskJournalRecord{Role: "aluna"}.identify(source, writer)
			return model.TaskSourceVerified, nil
		case row.assistantMessage():
			last = ref
		}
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
