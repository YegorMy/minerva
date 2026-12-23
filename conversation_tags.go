package minerva

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

func (s *Service) WriteConversationTag(ctx context.Context, auth model.Auth, r model.ConversationTagWrite) (model.ConversationTagAssignment, error) {
	store, ok := s.core.Repo.(interface {
		WriteConversationTag(context.Context, model.Auth, model.ConversationTagWrite) (model.ConversationTagAssignment, error)
	})
	if !ok {
		return model.ConversationTagAssignment{}, model.ErrDenied
	}
	return store.WriteConversationTag(ctx, auth, r)
}

func (s *Service) ListTaggedConversations(ctx context.Context, auth model.Auth, r model.TaggedConversationRequest) (model.TaggedConversationPage, error) {
	store, ok := s.core.Repo.(interface {
		ListTaggedConversations(context.Context, model.Auth, model.TaggedConversationRequest) (model.TaggedConversationPage, error)
	})
	if !ok {
		return model.TaggedConversationPage{}, model.ErrInvalid
	}
	return store.ListTaggedConversations(ctx, auth, r)
}
