package sqlite

import (
	"context"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var _ storage.ProjectionWriter = (*Store)(nil)

// ImportProjection is a G3 stub; the implementation lands with the tool.
func (s *Store) ImportProjection(ctx context.Context, auth model.Auth, p storage.Projection) error {
	return errors.New("not implemented")
}
