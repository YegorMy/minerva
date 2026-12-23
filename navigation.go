package minerva

import (
	"context"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

func (s *Service) MemoryStatus(ctx context.Context, auth model.Auth, r model.MemoryStatusRequest) (model.MemoryStatus, error) {
	reader, ok := s.core.Repo.(storage.MemoryStatusReader)
	if !ok {
		return model.MemoryStatus{}, model.ErrInvalid
	}
	return reader.MemoryStatus(ctx, auth, r)
}

func (s *Service) ListNodes(ctx context.Context, auth model.Auth, r model.NodeListRequest) (model.NodeListResult, error) {
	return s.core.Repo.ListNodes(ctx, auth, r, s.projects)
}

func (s *Service) OpenNode(ctx context.Context, auth model.Auth, r model.NodeOpenRequest) (model.NodeOpenResult, error) {
	return s.core.Repo.OpenNode(ctx, auth, r, s.projects)
}
