package minerva

import (
	"context"
	"strings"

	"aluna/minerva/model"
)

// WriteAgentNote checks literal quotations. Remember rechecks their visibility,
// the expected revision, context membership and request receipt in one transaction.
func (s *Service) WriteAgentNote(ctx context.Context, auth model.Auth, r model.AgentNoteWrite) (model.BeliefReceipt, error) {
	var zero model.BeliefReceipt
	if strings.TrimSpace(r.SessionID) == "" || len(r.SessionID) > 256 || r.ContextID == "" || len(r.Citations) > model.MaxEvidenceRefs {
		return zero, model.ErrInvalid
	}
	w := model.BeliefWrite{ID: r.ID, SpaceID: r.SpaceID, RequestID: r.RequestID, ExpectedRevision: r.ExpectedRevision, Statement: r.Statement,
		RecordKind: r.RecordKind, Reason: r.Reason, Basis: model.BasisReported, Status: model.StatusActive, HomeContexts: []string{r.ContextID}, Note: &model.NoteDetails{Assignee: r.Assignee}}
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
	switch r.Action {
	case "create":
		w.Note.SelfAssigned = r.Assignee == "self"
		if r.ID != "" || r.ExpectedRevision != 0 {
			return zero, model.ErrInvalid
		}
		if w.RecordKind == "" {
			w.RecordKind = model.RecordNote
		}
	case "update", "complete", "cancel", "retire":
		if r.ID == "" || r.ExpectedRevision < 1 {
			return zero, model.ErrInvalid
		}
		v, err := s.OpenMemory(ctx, auth, model.MemoryRef{Kind: model.RefBelief, ID: r.ID, Revision: r.ExpectedRevision})
		if err != nil {
			return zero, err
		}
		b := v.Belief
		if b == nil || b.Note == nil || b.SpaceID != r.SpaceID {
			return zero, model.ErrDenied
		}
		if w.RecordKind != "" && w.RecordKind != b.RecordKind {
			return zero, model.ErrInvalid
		}
		if b.Note.SelfAssigned {
			if auth.Principal != b.Note.Assignee {
				return zero, model.ErrDenied
			}
			if w.Note.Assignee != "" && w.Note.Assignee != b.Note.Assignee {
				return zero, model.ErrInvalid
			}
			w.Note.SelfAssigned = true
			if len(r.Citations) == 0 {
				if len(b.Evidence) > 0 && w.Statement != "" && w.Statement != b.Statement {
					return zero, model.ErrNoteCitation
				}
				w.Evidence, w.Attribution = b.Evidence, b.Attribution
			}
		} else if r.Assignee == "self" {
			return zero, model.ErrInvalid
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
		if b.Status != model.StatusActive {
			return zero, model.ErrConflict
		}
		switch r.Action {
		case "complete", "cancel":
			if !model.TaskKind(b.RecordKind) {
				return zero, model.ErrInvalid
			}
			w.Status = model.StatusCompleted
			if r.Action == "cancel" {
				w.Status = model.StatusArchived
			}
		case "retire":
			w.Status = model.StatusArchived
		}
	default:
		return zero, model.ErrInvalid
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
	for _, c := range r.Citations {
		if c.Quote == "" || c.Span.ValidateShape() != nil || len(c.Quote) != c.Span.End-c.Span.Start {
			return zero, model.ErrInvalid
		}
		q, err := s.OpenSpan(ctx, auth, c.Span)
		if err != nil {
			return zero, err
		}
		if q.Text != c.Quote {
			return zero, model.ErrInvalid
		}
		var attr model.Attribution
		switch q.Role {
		case "user":
			attr = model.AttributionUser
		case "assistant":
			attr = model.AttributionAssistant
		default:
			return zero, model.ErrInvalid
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
		if !w.Note.SelfAssigned || !model.TaskKind(w.RecordKind) {
			return zero, model.ErrNoteCitation
		}
		w.Basis, w.Attribution = model.BasisUnsupported, model.AttributionAssistant
	}
	return s.Remember(ctx, auth, w)
}
