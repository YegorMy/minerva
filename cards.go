package minerva

import (
	"aluna/minerva/model"
	"context"
)

func (s *Service) WriteCard(ctx context.Context, a model.Auth, r model.CardMutation) (model.CardReceipt, error) {
	store, ok := s.core.Repo.(interface {
		WriteCard(context.Context, model.Auth, model.CardMutation) (model.CardReceipt, error)
	})
	if !ok {
		return model.CardReceipt{}, model.ErrDenied
	}
	return store.WriteCard(ctx, a, r)
}
func (s *Service) ReadCard(ctx context.Context, a model.Auth, r model.CardLookup) (model.CardReadResult, error) {
	store, ok := s.core.Repo.(interface {
		ReadCard(context.Context, model.Auth, model.CardLookup) (model.CardReadResult, error)
	})
	if !ok {
		return model.CardReadResult{}, model.ErrInvalid
	}
	return store.ReadCard(ctx, a, r)
}
