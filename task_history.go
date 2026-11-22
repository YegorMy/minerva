package minerva

import (
	"context"

	"aluna/minerva/model"
)

func (s *Service) TaskHistory(ctx context.Context, auth model.Auth, r model.TaskHistoryRequest) (model.TaskHistoryPage, error) {
	store, ok := s.core.Repo.(interface {
		TaskHistory(context.Context, model.Auth, model.TaskHistoryRequest) (model.TaskHistoryPage, error)
	})
	if !ok {
		return model.TaskHistoryPage{}, model.ErrInvalid
	}
	return store.TaskHistory(ctx, auth, r)
}
