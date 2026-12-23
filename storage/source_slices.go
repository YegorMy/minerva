package storage

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// SliceReader returns guarded bytes for one slice. It must not escape its callback.
type SliceReader func(model.WindowSlice) ([]byte, error)

// WithSliceReader groups source reads in one snapshot when the store supports it.
// Other implementations keep their existing per-slice behavior. Each read still
// checks current authorization, revision, part hash and UTF-8 bounds.
func WithSliceReader(ctx context.Context, st interface {
	ReadSlice(context.Context, model.Auth, model.WindowSlice) ([]byte, error)
}, auth model.Auth, fn func(SliceReader) error) error {
	if batch, ok := st.(interface {
		WithSliceReader(context.Context, model.Auth, func(SliceReader) error) error
	}); ok {
		return batch.WithSliceReader(ctx, auth, fn)
	}
	return fn(func(sl model.WindowSlice) ([]byte, error) { return st.ReadSlice(ctx, auth, sl) })
}
