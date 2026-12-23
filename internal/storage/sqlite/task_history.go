package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

const taskRecordedAtLayout = "2006-01-02T15:04:05.000000000Z"

// Tasks and memos see the plain ErrInvalid in these; a card names the reason.
var (
	errSourceRole  = fmt.Errorf("%w", model.ErrInvalid)
	errSourceSpan  = fmt.Errorf("%w", model.ErrInvalid)
	errSourceQuote = fmt.Errorf("%w", model.ErrInvalid)
)

func taskConversationID(key model.TaskConversationKey) string {
	return app.ConversationID(key.SpaceID, key.Provider, key.Origin, key.ExternalID)
}

// The latest step is the lifecycle state. Belief status is its compatibility projection.
func (c *wctx) taskTransition(ctx context.Context, b model.Belief, t *model.TaskTransitionWrite) (*model.TaskTransitionReceipt, error) {
	var number int64
	var previous model.TaskStatus
	err := c.tx.QueryRowContext(ctx, `SELECT number,task_status FROM task_transitions
		WHERE task_id=? ORDER BY number DESC LIMIT 1`, b.ID).Scan(&number, &previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	isTask := b.Note != nil && model.TaskKind(b.RecordKind)
	if !isTask {
		if number != 0 {
			return nil, model.ErrConflict
		}
		return nil, nil
	}
	if t == nil {
		if number == 0 {
			return nil, model.ErrTaskSourceRequired
		}
		status := previous.BeliefStatus()
		if status == "" {
			status = string(previous) // a pre-migration state outside the lifecycle
		}
		if b.Status != status {
			return nil, model.ErrTaskSourceRequired
		}
		return nil, nil
	}
	if t.TaskStatus.BeliefStatus() != b.Status {
		// The correction guard may have changed the requested status.
		return nil, model.ErrConflict
	}
	var allowed bool
	switch previous {
	case "":
		allowed = t.TaskStatus == model.TaskCreated
	case model.TaskCreated, model.TaskReopened:
		allowed = t.TaskStatus == model.TaskCompleted || t.TaskStatus == model.TaskCancelled || t.TaskStatus == model.TaskRetired
	case model.TaskCompleted, model.TaskCancelled, model.TaskArchivedUnknown:
		allowed = t.TaskStatus == model.TaskReopened
	}
	if !allowed {
		return nil, model.ErrConflict
	}

	var decisionID, decisionTurn string
	decisionBody := "{}"
	if t.Decision != nil {
		decisionID, decisionTurn = taskConversationID(t.Decision.Conversation), t.Decision.TurnID
		if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, decisionID); err != nil {
			return nil, err
		}
		body, err := json.Marshal(t.Decision)
		if err != nil {
			return nil, err
		}
		decisionBody = string(body)
	}
	source, sourceID, state, err := c.prepareTaskSource(ctx, t, b.Author)
	if err != nil {
		return nil, err
	}
	sourceBody, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	number++
	_, err = c.tx.ExecContext(ctx, `INSERT INTO task_transitions(task_id,number,belief_revision,previous_status,task_status,
		author,recorded_at,reason,decision_conversation_id,decision_turn_id,decision,source_conversation_id,source_state,source,source_event_id,source_version)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1)`, b.ID, number, b.Revision, previous, t.TaskStatus, b.Author, b.RecordedAt.Format(taskRecordedAtLayout),
		b.Reason, decisionID, decisionTurn, decisionBody, sourceID, state, string(sourceBody), taskSourceEventID(&source))
	if err != nil {
		return nil, err
	}
	return &model.TaskTransitionReceipt{Number: number, TaskStatus: t.TaskStatus, SourceState: state}, nil
}

func (c *wctx) prepareTaskSource(ctx context.Context, t *model.TaskTransitionWrite, writer string) (model.TaskTransitionSource, string, model.TaskSourceState, error) {
	source := model.TaskTransitionSource{TaskSourceChoice: t.Source, Journal: t.Journal}
	if t.Journal != nil {
		conversationID := taskConversationID(t.Journal.Conversation)
		if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, conversationID); err != nil {
			return source, "", "", err
		}
		if t.Journal.EventExternalID != "" {
			id := taskJournalEventID(t.Journal)
			if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, id); err != nil {
				return source, "", "", err
			}
		}
		state, err := resolveTaskJournalSource(ctx, c.tx, &source, writer)
		if err != nil {
			return source, "", "", err
		}
		if source.Ref != nil && t.Journal.EventExternalID == "" {
			if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, source.Ref.EventID); err != nil {
				return source, "", "", err
			}
		}
		return source, conversationID, state, nil
	}

	ref := *t.Source.Ref
	info, err := eventStateQ(ctx, c.tx, ref.EventID)
	if errors.Is(err, sql.ErrNoRows) {
		err = c.missing()
	}
	if err != nil {
		return source, "", "", err
	}
	if info.space != c.space {
		return source, "", "", model.ErrDenied
	}
	if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, ref.EventID); err != nil {
		return source, "", "", err
	}
	if info.deleted {
		return source, "", "", model.ErrDeleted
	}
	var conversationID, provider string
	var body, raw []byte
	err = c.tx.QueryRowContext(ctx, `SELECT e.conversation_id,c.provider,r.body,r.raw FROM events e
		JOIN conversations c ON c.id=e.conversation_id
		JOIN event_revisions r ON r.event_id=e.id WHERE e.id=? AND r.revision=?`, ref.EventID, ref.Revision).Scan(&conversationID, &provider, &body, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		err = c.missing()
	}
	if err != nil {
		return source, "", "", err
	}
	if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, conversationID); err != nil {
		return source, "", "", err
	}
	var ev model.Event
	if err := json.Unmarshal(body, &ev); err != nil {
		return source, "", "", err
	}
	if ev.Role != "user" && ev.Role != "assistant" {
		return source, "", "", errSourceRole
	}
	if t.Source.Span != nil {
		text, err := t.Source.Span.Extract(ev.Parts)
		if err != nil {
			return source, "", "", errSourceSpan
		}
		if text != t.Source.Quote {
			return source, "", "", errSourceQuote
		}
	}
	if ev.Role == "user" {
		source.Role = "person"
	} else {
		source.Role = "agent"
	}
	if provider == "aluna" {
		var row taskJournalRecord
		if json.Unmarshal(raw, &row) == nil && row.Kind == "message" {
			row.identify(&source, writer)
		}
	}
	return source, conversationID, model.TaskSourceVerified, nil
}

func taskHistorySummary(ctx context.Context, q querier, id string) (model.TaskStatus, int64, error) {
	var status model.TaskStatus
	var count int64
	err := q.QueryRowContext(ctx, `SELECT task_status,number FROM task_transitions
		WHERE task_id=? ORDER BY number DESC LIMIT 1`, id).Scan(&status, &count)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return status, count, err
}

const taskTransitionColumns = `task_id,belief_revision,number,previous_status,task_status,author,
	recorded_at,reason,baseline,decision_conversation_id,decision,source_conversation_id,source_state,source,source_version`

func scanTaskTransition(row interface{ Scan(...any) error }) (model.TaskTransition, error) {
	t := model.TaskTransition{Ref: model.MemoryRef{Kind: model.RefBelief}}
	var recordedAt, decision, source string
	err := row.Scan(&t.Ref.ID, &t.Ref.Revision, &t.Number, &t.PreviousStatus, &t.TaskStatus, &t.Author,
		&recordedAt, &t.Reason, &t.Baseline, &t.DecisionConversationID, &decision, &t.SourceConversationID, &t.SourceState, &source, &t.SourceVersion)
	if err != nil {
		return t, err
	}
	t.RecordedAt, err = time.Parse(time.RFC3339Nano, recordedAt)
	if err != nil {
		return t, err
	}
	if t.DecisionConversationID != "" {
		if err := json.Unmarshal([]byte(decision), &t.Decision); err != nil {
			return t, err
		}
	}
	if t.SourceState != "" {
		if err := json.Unmarshal([]byte(source), &t.Source); err != nil {
			return t, err
		}
	}
	return t, nil
}

// Each endpoint is independently protected. The decision may name a conversation
// that has not been imported and the source may still name a pending journal address.
func (s *Store) redactTaskTransition(ctx context.Context, q querier, auth model.Auth, space string, t *model.TaskTransition) error {
	if t.DecisionConversationID != "" {
		if err := s.authorize(ctx, auth, space, policy.SourceRead, t.DecisionConversationID); err != nil {
			if !errors.Is(err, model.ErrDenied) {
				return err
			}
			t.DecisionConversationID, t.Decision = "", nil
		} else if deleted, err := taskConversationDeleted(ctx, q, t.DecisionConversationID); err != nil {
			return err
		} else if deleted {
			t.DecisionConversationID, t.Decision = "", nil
		}
	}
	if t.Source == nil {
		return nil
	}
	eventID := taskSourceEventID(t.Source)
	for _, id := range []string{t.SourceConversationID, eventID} {
		if id == "" {
			continue
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, id); err != nil {
			if !errors.Is(err, model.ErrDenied) {
				return err
			}
			t.Source, t.SourceConversationID, t.SourceState, t.SourceVersion = nil, "", "", 0
			return nil
		}
	}
	deleted, err := taskConversationDeleted(ctx, q, t.SourceConversationID)
	if err != nil {
		return err
	}
	if eventID != "" && !deleted {
		info, err := eventStateQ(ctx, q, eventID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		deleted = info.deleted || (t.Source.Ref != nil && errors.Is(err, sql.ErrNoRows))
	}
	if deleted {
		t.Source, t.SourceConversationID, t.SourceUnavailable = nil, "", true
	}
	return nil
}

func taskConversationDeleted(ctx context.Context, q querier, id string) (bool, error) {
	var deleted bool
	err := q.QueryRowContext(ctx, "SELECT deleted FROM conversations WHERE id=?", id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return deleted, err
}

func taskNoteHead(ctx context.Context, q querier, auth model.Auth, space, id string) (noteHead, error) {
	h := noteHead{ref: model.MemoryRef{Kind: model.RefBelief, ID: id}}
	err := q.QueryRowContext(ctx, `SELECT b.current_revision,coalesce(o.merged_into,o.id) FROM context_notes n
		JOIN beliefs b ON b.id=n.belief_id JOIN owner_contexts o ON o.id=n.context_id
		WHERE n.space_id=? AND n.belief_id=?`, space, id).Scan(&h.ref.Revision, &h.project)
	if errors.Is(err, sql.ErrNoRows) {
		return h, missingFor(auth)
	}
	if err != nil {
		return h, err
	}
	return h, nil
}

func (s *Store) TaskHistory(ctx context.Context, auth model.Auth, r model.TaskHistoryRequest) (model.TaskHistoryPage, error) {
	var out model.TaskHistoryPage
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, r.TaskID); err != nil {
		return out, err
	}
	if r.Limit == 0 {
		r.Limit = 30
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()

	h, err := taskNoteHead(ctx, tx, auth, r.SpaceID, r.TaskID)
	if err != nil {
		return out, err
	}
	visible, err := s.visibleNoteHead(ctx, tx, auth, r.SpaceID, h)
	if err != nil {
		return out, err
	}
	if !visible {
		return out, missingFor(auth)
	}
	out.TaskStatus, out.TransitionCount, err = taskHistorySummary(ctx, tx, r.TaskID)
	if err != nil {
		return out, err
	}
	if out.TransitionCount == 0 {
		return model.TaskHistoryPage{}, missingFor(auth)
	}
	out.Task = h.ref
	out.Transitions = []model.TaskTransition{}
	query := "SELECT " + taskTransitionColumns + " FROM task_transitions WHERE task_id=?"
	args := []any{r.TaskID}
	if r.Before > 0 {
		query += " AND number<?"
		args = append(args, r.Before)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY number DESC LIMIT ?", append(args, r.Limit+1)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.Transitions) == r.Limit {
			out.NextBefore = out.Transitions[r.Limit-1].Number
			break
		}
		step, err := scanTaskTransition(rows)
		if err != nil {
			return out, err
		}
		out.Transitions = append(out.Transitions, step)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	for i := range out.Transitions {
		step := &out.Transitions[i]
		if err := s.redactTaskTransition(ctx, tx, auth, r.SpaceID, step); err != nil {
			return model.TaskHistoryPage{}, err
		}
		step.SourceCorrections, err = s.taskSourceCorrections(ctx, tx, auth, r.SpaceID, *step)
		if err != nil {
			return model.TaskHistoryPage{}, err
		}
	}
	return out, nil
}

func (s *ReadStore) TaskHistory(ctx context.Context, auth model.Auth, r model.TaskHistoryRequest) (model.TaskHistoryPage, error) {
	return s.st.TaskHistory(ctx, auth, r)
}
