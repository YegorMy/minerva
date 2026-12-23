package ownerclient

import (
	"context"

	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
)

// ErrUnknownOperation means the running owner does not implement the requested operation.
var ErrUnknownOperation = ownersocket.ErrUnknownOperation

// SurfaceCards reads card headers for a turn without recording an impression or a use.
func (c *Client) SurfaceCards(ctx context.Context, req model.SurfaceCardsRequest) (model.SurfaceCardsResult, error) {
	if err := req.Validate(); err != nil {
		return model.SurfaceCardsResult{}, err
	}
	return call[model.SurfaceCardsResult](ctx, c, "/read", ownersocket.CardSurfaceMethod, req)
}
