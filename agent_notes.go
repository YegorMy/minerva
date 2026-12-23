package minerva

import (
	"context"
	"strings"

	"github.com/YegorMy/minerva/model"
)

type agentNoteStore interface {
	ReplayAgentNote(context.Context, model.Auth, model.AgentNoteWrite, *model.BeliefWrite) (*model.BeliefReceipt, error)
	RememberAgentNote(context.Context, model.Auth, model.AgentNoteWrite, model.BeliefWrite) (model.BeliefReceipt, error)
}

// ReplayAgentNote checks an existing receipt without a write or a live turn.
func (s *Service) ReplayAgentNote(ctx context.Context, auth model.Auth, r model.AgentNoteWrite) (*model.BeliefReceipt, error) {
	store, ok := s.beliefs.(agentNoteStore)
	if !ok {
		return nil, nil
	}
	// Ordinary edits originally stored a belief digest. Reconstruct that input
	// from the requested revision even if the host's active turn is already over.
	if r.Source == nil && r.TransitionSource == nil && r.Pinned == nil {
		w, err := s.prepareAgentNote(ctx, auth, r)
		if err != nil {
			return nil, err
		}
		if !w.Note.Pinned {
			return store.ReplayAgentNote(ctx, auth, r, &w)
		}
	}
	return store.ReplayAgentNote(ctx, auth, r, nil)
}

// WriteAgentNote checks literal quotations. Remember rechecks their visibility,
// the expected revision, context membership and request receipt in one transaction.
func (s *Service) WriteAgentNote(ctx context.Context, auth model.Auth, r model.AgentNoteWrite) (model.BeliefReceipt, error) {
	if strings.TrimSpace(r.SessionID) == "" || len(r.SessionID) > 256 || r.PinBudget < 0 || len(r.Citations) > model.MaxEvidenceRefs {
		return model.BeliefReceipt{}, model.InvalidField("supply a nonblank session_id within 256 bytes and at most 64 citations; the configured pin budget must be nonnegative")
	}
	if r.Source != nil || r.TransitionSource != nil {
		if replay, err := s.ReplayAgentNote(ctx, auth, r); err != nil {
			return model.BeliefReceipt{}, err
		} else if replay != nil {
			return *replay, nil
		}
	}
	w, err := s.prepareAgentNote(ctx, auth, r)
	if err != nil {
		return model.BeliefReceipt{}, err
	}
	if store, ok := s.beliefs.(agentNoteStore); ok && (w.Transition != nil || r.Pinned != nil || w.Note.Pinned) {
		return store.RememberAgentNote(ctx, auth, r, w)
	}
	return s.Remember(ctx, auth, w)
}

func (s *Service) prepareAgentNote(ctx context.Context, auth model.Auth, r model.AgentNoteWrite) (model.BeliefWrite, error) {
	var zero model.BeliefWrite
	w := model.BeliefWrite{PlacementSource: r.PlacementSource, ID: r.ID, SpaceID: r.SpaceID, RequestID: r.RequestID, ExpectedRevision: r.ExpectedRevision, Statement: r.Statement,
		RecordKind: r.RecordKind, Reason: r.Reason, Basis: model.BasisReported, Status: model.StatusActive, Note: &model.NoteDetails{Assignee: r.Assignee}}
	if r.Source != nil && (r.Source.Kind != model.TaskSourceOwnerTurn || r.Source.Quote == "" || len(r.Source.Quote) > model.MaxStatementBytes || len(r.Citations) > 0 || r.TransitionSource != nil || (r.Action != "create" && r.Action != "update")) {
		return zero, model.ErrPinSource
	}
	if r.ContextID != "" {
		w.HomeContexts = []string{r.ContextID}
	}
	name, named := strings.CutPrefix(auth.Principal, "agent:")
	named = named && model.ValidAgentName(name)
	if !named && (r.Assignee == "self" || strings.HasPrefix(r.Assignee, "agent:")) {
		return zero, model.ErrNamedAgent
	}
	if named {
		w.Note.SessionID, w.Note.RequestID = r.SessionID, r.RequestID
	}
	if r.Assignee == "self" {
		w.Note.Assignee = auth.Principal
	}
	var taskStatus model.TaskStatus
	switch r.Action {
	case "create":
		w.Note.SelfAssigned = r.Assignee == "self"
		if r.ID != "" || r.ExpectedRevision != 0 || (r.ContextID == "" && (r.Pinned == nil || !*r.Pinned)) {
			return zero, model.InvalidField("create requires context_id unless pinned globally; omit id and expected_revision")
		}
		if w.RecordKind == "" {
			w.RecordKind = model.RecordNote
		}
		if model.TaskKind(w.RecordKind) {
			taskStatus = model.TaskCreated
		}
	case "update", "complete", "cancel", "retire", "reopen":
		if r.ID == "" || r.ExpectedRevision < 1 {
			return zero, model.InvalidField("this action requires id and a positive expected_revision")
		}
		open := s.OpenMemory
		if store, ok := s.reader.(interface {
			OpenRevisionForWrite(context.Context, model.Auth, model.MemoryRef) (model.MemoryView, error)
		}); ok {
			open = store.OpenRevisionForWrite
		}
		v, err := open(ctx, auth, model.MemoryRef{Kind: model.RefBelief, ID: r.ID, Revision: r.ExpectedRevision})
		if err != nil {
			return zero, err
		}
		b := v.Belief
		if b == nil || b.Note == nil || b.SpaceID != r.SpaceID {
			return zero, model.ErrDenied
		}
		if r.ContextID == "" {
			w.HomeContexts = b.HomeContexts // original revision is part of the legacy replay digest
			w.InheritNoteHome = true
		}
		if w.RecordKind != "" && w.RecordKind != b.RecordKind {
			return zero, model.InvalidField("record_kind cannot change on an existing note")
		}
		if b.Note.SelfAssigned {
			if auth.Principal != b.Note.Assignee {
				return zero, model.ErrDenied
			}
			if w.Note.Assignee != "" && w.Note.Assignee != b.Note.Assignee {
				return zero, model.InvalidField("keep the original assignee on a self-assigned task")
			}
			w.Note.SelfAssigned = true
		} else if r.Assignee == "self" {
			return zero, model.InvalidField("choose self when creating the task")
		}
		isTask := model.TaskKind(b.RecordKind)
		w.Note.Pinned = b.Note.Pinned
		if (isTask || b.Note.Pinned || r.Pinned != nil || r.Action == "retire") && len(r.Citations) == 0 && r.Source == nil {
			// Editing a pinned note can compress the wording while keeping its provenance.
			canReword := b.Note.Pinned && r.Action == "update"
			if !canReword && len(b.Evidence) > 0 && w.Statement != "" && w.Statement != b.Statement {
				return zero, model.ErrNoteCitation
			}
			w.Evidence, w.Attribution = b.Evidence, b.Attribution
		}
		w.RecordKind = b.RecordKind
		if w.Statement == "" {
			w.Statement = b.Statement
		}
		if w.Note.Assignee == "" {
			w.Note.Assignee = b.Note.Assignee
		}
		w.Note.Due = b.Note.Due
		w.Note.Urgent, w.Note.TagIDs = b.Note.Urgent, b.Note.TagIDs
		w.InheritNoteTags = r.TagIDs == nil
		if b.Status != model.StatusActive {
			switch {
			case r.Action == "reopen" && isTask && (b.Status == model.StatusCompleted || b.Status == model.StatusArchived):
			case r.Action == "update" && isTask:
				w.Status = b.Status
				if w.Reason == "" {
					w.Reason = b.Reason
				}
			default:
				return zero, model.ErrConflict
			}
		}
		switch r.Action {
		case "complete", "cancel", "reopen":
			if !isTask {
				return zero, model.InvalidField("complete, cancel and reopen apply only to a commitment or plan")
			}
			switch r.Action {
			case "complete":
				taskStatus = model.TaskCompleted
			case "cancel":
				taskStatus = model.TaskCancelled
			case "reopen":
				taskStatus = model.TaskReopened
			}
		case "retire":
			w.Status = model.StatusArchived
			if isTask {
				taskStatus = model.TaskRetired
			}
		}
	default:
		return zero, model.InvalidField("action must be create, update, complete, cancel, retire or reopen")
	}
	if r.Pinned != nil {
		if model.TaskKind(w.RecordKind) {
			return zero, model.ErrPinTask
		}
		if r.Action != "create" && r.Action != "update" {
			return zero, model.InvalidField("set pinned only on create or update")
		}
		w.Note.Pinned = *r.Pinned
	}
	if taskStatus != "" {
		w.Status = taskStatus.BeliefStatus()
	}
	if r.TransitionSource != nil {
		if taskStatus == "" {
			return zero, model.ErrTransitionSourceAction
		}
		transition, err := agentTaskTransition(r, taskStatus)
		if err != nil {
			return zero, err
		}
		w.Transition = transition
	}
	if len(r.RelatedAdd) > 0 || len(r.RelatedRemove) > 0 {
		if r.Action != "update" || !model.TaskKind(w.RecordKind) {
			return zero, model.ErrTaskLinkUpdate
		}
		w.TaskLinks = &model.TaskLinkChanges{Add: r.RelatedAdd, Remove: r.RelatedRemove}
	}
	if r.Urgent != nil || r.TagIDs != nil {
		if !model.TaskKind(w.RecordKind) {
			return zero, model.ErrTaskFields
		}
		if r.Action != "create" && r.Action != "update" {
			return zero, model.ErrTaskUpdate
		}
		if r.Urgent != nil {
			w.Note.Urgent = *r.Urgent
		}
		if r.TagIDs != nil {
			w.Note.TagIDs = *r.TagIDs
		}
	}
	if r.Due != nil {
		w.Note.Due = *r.Due
	}
	citations := r.Citations
	if r.Source != nil {
		if !w.Note.Pinned || model.TaskKind(w.RecordKind) {
			return zero, model.ErrPinSource
		}
		if r.Decision == nil || r.Decision.Conversation.SpaceID != r.SpaceID || r.Decision.Conversation.Provider != "aluna" || r.Decision.Conversation.Origin == "" || r.Decision.TurnID == "" {
			return zero, model.ErrTaskTurnUnavailable
		}
		if r.OwnerEventID == "" {
			return zero, model.ErrTaskOwnerMessageAbsent
		}
		store, ok := s.beliefs.(interface {
			OwnerTurnSpan(context.Context, model.Auth, model.TaskJournalSource, string) (model.SpanRef, error)
		})
		if !ok {
			return zero, model.InvalidField("owner_turn requires a store that supports current-turn quotations")
		}
		span, err := store.OwnerTurnSpan(ctx, auth, model.TaskJournalSource{Conversation: r.Decision.Conversation, TurnID: r.Decision.TurnID, EventExternalID: r.OwnerEventID}, r.Source.Quote)
		if err != nil {
			return zero, err
		}
		citations = []model.NoteCitation{{Span: span, Quote: r.Source.Quote}}
	}
	for _, c := range citations {
		if c.Quote == "" || c.Span.ValidateShape() != nil || len(c.Quote) != c.Span.End-c.Span.Start {
			return zero, model.InvalidField("citations require exact spans and matching nonempty UTF-8 byte ranges")
		}
		q, err := s.OpenSpan(ctx, auth, c.Span)
		if err != nil {
			return zero, err
		}
		if q.Text != c.Quote {
			return zero, model.InvalidField("quote must match the cited text exactly")
		}
		var attr model.Attribution
		switch q.Role {
		case "user":
			attr = model.AttributionUser
		case "assistant":
			attr = model.AttributionAssistant
		default:
			return zero, model.InvalidField("cite a user or assistant message")
		}
		if w.Attribution == "" {
			w.Attribution = attr
		} else if w.Attribution != attr {
			w.Attribution = model.AttributionMixed
		}
		span := c.Span
		w.Evidence = append(w.Evidence, model.EvidenceRef{Span: &span})
	}
	if len(w.Evidence) == 0 {
		if !model.TaskKind(w.RecordKind) {
			return zero, model.ErrNoteCitation
		}
		if taskStatus == model.TaskCreated && r.TransitionSource == nil && !w.Note.SelfAssigned {
			return zero, model.ErrTaskSourceRequired
		}
		w.Basis, w.Attribution = model.BasisUnsupported, model.AttributionAssistant
	}
	return w, nil
}

func agentTaskTransition(r model.AgentNoteWrite, status model.TaskStatus) (*model.TaskTransitionWrite, error) {
	choice := *r.TransitionSource
	if err := choice.Validate(); err != nil {
		return nil, err
	}
	t := &model.TaskTransitionWrite{TaskStatus: status, Source: choice, Decision: r.Decision}
	if choice.Kind == model.TaskSourceRef {
		return t, nil
	}
	if r.Decision == nil {
		return nil, model.ErrTaskTurnUnavailable
	}
	t.Journal = &model.TaskJournalSource{Conversation: r.Decision.Conversation, TurnID: r.Decision.TurnID}
	if choice.Kind == model.TaskSourceOwnerTurn {
		if r.OwnerEventID == "" {
			return nil, model.ErrTaskOwnerMessageAbsent
		}
		t.Journal.EventExternalID = r.OwnerEventID
	}
	return t, nil
}

func (s *Service) ReadMemo(ctx context.Context, auth model.Auth, r model.MemoRequest) (model.MemoResult, error) {
	store, ok := s.core.Repo.(interface {
		ReadMemo(context.Context, model.Auth, model.MemoRequest) (model.MemoResult, error)
	})
	if !ok {
		return model.MemoResult{}, model.InvalidField("memory_memo requires storage with pinned note support")
	}
	return store.ReadMemo(ctx, auth, r)
}
