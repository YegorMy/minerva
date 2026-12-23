package minerva

import (
	"context"
	"github.com/YegorMy/minerva/model"
)

func (s *Service) WriteTaskTag(ctx context.Context, auth model.Auth, r model.TaskTagWrite) (model.TaskTag, error) {
	store, ok := s.core.Repo.(interface {
		WriteTaskTag(context.Context, model.Auth, model.TaskTagWrite) (model.TaskTag, error)
	})
	if !ok {
		return model.TaskTag{}, model.ErrDenied
	}
	return store.WriteTaskTag(ctx, auth, r)
}
func (s *Service) ListTaskTags(ctx context.Context, auth model.Auth, r model.TaskTagLookup) (model.TaskTagPage, error) {
	store, ok := s.core.Repo.(interface {
		ListTaskTags(context.Context, model.Auth, model.TaskTagLookup) (model.TaskTagPage, error)
	})
	if !ok {
		return model.TaskTagPage{}, model.ErrInvalid
	}
	return store.ListTaskTags(ctx, auth, r)
}

func (s *Service) ListTasks(ctx context.Context, auth model.Auth, r model.TaskListRequest) (model.TaskList, error) {
	store, ok := s.core.Repo.(interface {
		ListTasks(context.Context, model.Auth, model.TaskListRequest) (model.TaskList, error)
	})
	if !ok {
		return model.TaskList{}, model.ErrInvalid
	}
	return store.ListTasks(ctx, auth, r)
}
