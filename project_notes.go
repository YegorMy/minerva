package minerva

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

func (s *Service) WriteProjectNote(ctx context.Context, auth model.Auth, r model.ProjectNoteWrite) (model.ProjectNoteReceipt, error) {
	store, ok := s.core.Repo.(interface {
		WriteProjectNote(context.Context, model.Auth, model.ProjectNoteWrite) (model.ProjectNoteReceipt, error)
	})
	if !ok {
		return model.ProjectNoteReceipt{}, model.ErrDenied
	}
	return store.WriteProjectNote(ctx, auth, r)
}

func (s *Service) ReadProjectNotes(ctx context.Context, auth model.Auth, r model.ProjectNoteLookup) (model.ProjectNotePage, error) {
	store, ok := s.core.Repo.(interface {
		ReadProjectNotes(context.Context, model.Auth, model.ProjectNoteLookup) (model.ProjectNotePage, error)
	})
	if !ok {
		return model.ProjectNotePage{}, model.InvalidField("project_note_read requires storage with project note support")
	}
	return store.ReadProjectNotes(ctx, auth, r)
}
