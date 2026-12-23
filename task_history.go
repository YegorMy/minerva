package minerva

import (
	"context"

	"github.com/YegorMy/minerva/model"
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

func (s *Service) ConversationTaskHistory(ctx context.Context, auth model.Auth, r model.ConversationTaskHistoryRequest) (model.ConversationTaskHistoryPage, error) {
	store, ok := s.core.Repo.(interface {
		ConversationTaskHistory(context.Context, model.Auth, model.ConversationTaskHistoryRequest) (model.ConversationTaskHistoryPage, error)
	})
	if !ok {
		return model.ConversationTaskHistoryPage{}, model.ErrInvalid
	}
	return store.ConversationTaskHistory(ctx, auth, r)
}

func (s *Service) CorrectTaskTransitionSource(ctx context.Context, auth model.Auth, r model.TaskSourceCorrectionRequest) (model.TaskTransition, error) {
	store, ok := s.core.Repo.(interface {
		CorrectTaskTransitionSource(context.Context, model.Auth, model.TaskSourceCorrectionRequest) (model.TaskTransition, error)
	})
	if !ok {
		return model.TaskTransition{}, model.ErrDenied
	}
	return store.CorrectTaskTransitionSource(ctx, auth, r)
}
