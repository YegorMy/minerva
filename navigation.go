package minerva

import (
	"context"

	"aluna/minerva/model"
)

func (s *Service) ListNodes(ctx context.Context, auth model.Auth, r model.NodeListRequest) (model.NodeListResult, error) {
	return s.core.Repo.ListNodes(ctx, auth, r, s.projects)
}

func (s *Service) OpenNode(ctx context.Context, auth model.Auth, r model.NodeOpenRequest) (model.NodeOpenResult, error) {
	return s.core.Repo.OpenNode(ctx, auth, r, s.projects)
}
