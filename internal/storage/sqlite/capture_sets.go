package sqlite

import (
	"context"
	"encoding/json"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

type captureSetKey struct {
	store *Store
	sha   string
}

type captureSet struct {
	raw     string
	windows []model.WindowRef
}

// captureSetTx is only called after capture ownership/space checks. Sets are
// immutable hash-only metadata; source authorization/deletion is still checked
// by readArtifactTx on every LoadCapture, including a cache hit.
func (s *Store) captureSetTx(ctx context.Context, c querier, hash string) (captureSet, error) {
	key := captureSetKey{s, hash}
	reuse := storage.SourceReuseFrom(ctx)
	if reuse != nil {
		if v, ok := reuse.Get("capture-set", key); ok {
			return v.(captureSet), nil
		}
	}
	var set captureSet
	if err := c.QueryRowContext(ctx, "SELECT window_set_json FROM extraction_window_sets WHERE sha256=?", hash).Scan(&set.raw); err != nil {
		return set, err
	}
	if shaHex([]byte(set.raw)) != hash || json.Unmarshal([]byte(set.raw), &set.windows) != nil {
		return captureSet{}, model.ErrConflict
	}
	if reuse != nil {
		reuse.Put("capture-set", key, set) // one exact set, bounded to this operation
	}
	return set, nil
}

// copyWindows preserves LoadCapture's independently mutable result. A caller
// must not be able to change the set returned for another window in the operation.
func copyWindows(in []model.WindowRef) []model.WindowRef {
	if in == nil {
		return nil
	}
	out := append([]model.WindowRef{}, in...)
	for i := range out {
		if in[i].Slices != nil {
			out[i].Slices = append([]model.WindowSlice{}, in[i].Slices...)
		}
		for j := range out[i].Slices {
			sl := &out[i].Slices[j]
			if sl.OccurredAt != nil {
				v := *sl.OccurredAt
				sl.OccurredAt = &v
			}
			if sl.SourceTime != nil {
				v := *sl.SourceTime
				sl.SourceTime = &v
			}
		}
	}
	return out
}
