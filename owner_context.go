package minerva

import (
	"context"

	"aluna/minerva/model"
)

type ownerContextReader interface {
	FindOwnerContexts(context.Context, model.Auth, model.ContextLookup) (model.ContextMatches, error)
}
type ownerContextWriter interface {
	WriteOwnerContext(context.Context, model.Auth, model.ContextWrite) (model.OwnerContext, error)
}

func (s *Service) FindOwnerContexts(ctx context.Context, auth model.Auth, r model.ContextLookup) (model.ContextMatches, error) {
	store, ok := s.core.Repo.(ownerContextReader)
	if !ok {
		return model.ContextMatches{}, model.ErrInvalid
	}
	return store.FindOwnerContexts(ctx, auth, r)
}

func (s *Service) WriteOwnerContext(ctx context.Context, auth model.Auth, r model.ContextWrite) (model.OwnerContext, error) {
	store, ok := s.core.Repo.(ownerContextWriter)
	if !ok {
		return model.OwnerContext{}, model.ErrDenied
	}
	return store.WriteOwnerContext(ctx, auth, r)
}

func (s *Service) FindOwnerMarks(ctx context.Context, auth model.Auth, r model.MarkLookup) (model.MarkPage, error) {
	store, ok := s.core.Repo.(interface {
		FindOwnerMarks(context.Context, model.Auth, model.MarkLookup) (model.MarkPage, error)
	})
	if !ok {
		return model.MarkPage{}, model.ErrInvalid
	}
	return store.FindOwnerMarks(ctx, auth, r)
}

func (s *Service) WriteOwnerMark(ctx context.Context, auth model.Auth, r model.MarkWrite) (model.OwnerMark, error) {
	store, ok := s.core.Repo.(interface {
		WriteOwnerMark(context.Context, model.Auth, model.MarkWrite) (model.OwnerMark, error)
	})
	if !ok {
		return model.OwnerMark{}, model.ErrDenied
	}
	return store.WriteOwnerMark(ctx, auth, r)
}
