package ownerclient

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// ReadMemo returns the global and selected context memos in one owner call.
func (c *Client) ReadMemo(ctx context.Context, req model.MemoRequest) (model.MemoResult, error) {
	return call[model.MemoResult](ctx, c, "/read", "memo.read", req)
}
