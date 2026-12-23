package minerva

import (
	"context"

	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/internal/adapters/codex"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

type ownerContextReader interface {
	FindOwnerContexts(context.Context, model.Auth, model.ContextLookup) (model.ContextMatches, error)
}
type ownerContextWriter interface {
	WriteOwnerContext(context.Context, model.Auth, model.ContextWrite) (model.OwnerContext, error)
}

func (s *Service) MoveAreaItem(ctx context.Context, auth model.Auth, r model.AreaMove) (model.AreaMoveReceipt, error) {
	store, ok := s.core.Repo.(interface {
		MoveAreaItem(context.Context, model.Auth, model.AreaMove) (model.AreaMoveReceipt, error)
	})
	if !ok {
		return model.AreaMoveReceipt{}, model.ErrDenied
	}
	return store.MoveAreaItem(ctx, auth, r)
}

func (s *Service) AreaTree(ctx context.Context, auth model.Auth, r model.AreaTreeRequest) (model.AreaTreeResult, error) {
	store, ok := s.core.Repo.(interface {
		AreaTree(context.Context, model.Auth, model.AreaTreeRequest) (model.AreaTreeResult, error)
	})
	if !ok {
		return model.AreaTreeResult{}, model.ErrInvalid
	}
	return store.AreaTree(ctx, auth, r)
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

func (s *Service) ContextOverview(ctx context.Context, auth model.Auth, r model.ContextOverviewRequest) (model.ContextOverview, error) {
	if r.Provider != "" || r.SessionID != "" || r.Origin != "" {
		if r.SessionID == "" || r.Origin == "" || r.ConversationID != "" {
			return model.ContextOverview{}, model.ErrOverviewSession
		}
		key := r.SessionID
		switch r.Provider {
		case "aluna":
			key = aluna.SessionKey(key)
		case "claude":
			key = claude.SessionKey(key)
		case "codex":
			key = codex.SessionKey(key)
		case "chatgpt":
		default:
			return model.ContextOverview{}, model.ErrOverviewSession
		}
		r.ConversationID = app.ConversationID(r.SpaceID, r.Provider, r.Origin, key)
	}
	store, ok := s.core.Repo.(interface {
		ContextOverview(context.Context, model.Auth, model.ContextOverviewRequest) (model.ContextOverview, error)
	})
	if !ok {
		return model.ContextOverview{}, model.ErrOverviewBackend
	}
	return store.ContextOverview(ctx, auth, r)
}

func (s *Service) EditTag(ctx context.Context, auth model.Auth, r model.TagEdit) (model.TagReceipt, error) {
	store, ok := s.core.Repo.(interface {
		EditTag(context.Context, model.Auth, model.TagEdit) (model.TagReceipt, error)
	})
	if !ok {
		return model.TagReceipt{}, model.ErrDenied
	}
	return store.EditTag(ctx, auth, r)
}
func (s *Service) FindTags(ctx context.Context, auth model.Auth, r model.TagFind) (model.TagPage, error) {
	store, ok := s.core.Repo.(interface {
		FindTags(context.Context, model.Auth, model.TagFind) (model.TagPage, error)
	})
	if !ok {
		return model.TagPage{}, model.ErrInvalid
	}
	return store.FindTags(ctx, auth, r)
}
