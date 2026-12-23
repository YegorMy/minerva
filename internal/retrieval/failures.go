package retrieval

import (
	"context"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/model"
)

var (
	errVectorCount      = fmt.Errorf("vector_count: %w", model.ErrInvalid)
	errVectorDimensions = fmt.Errorf("vector_dimensions: %w", model.ErrInvalid)
	errVectorNonfinite  = fmt.Errorf("vector_nonfinite: %w", model.ErrInvalid)
	errVectorZero       = fmt.Errorf("vector_zero_cosine: %w", model.ErrInvalid)
	errVectorNorm       = fmt.Errorf("vector_norm: %w", model.ErrInvalid)
)

// BuildFailureReason maps errors to a closed set of diagnostics for the eval
// report. It never formats an underlying error or emits model/source text.
func BuildFailureReason(err error) string {
	for _, pair := range []struct {
		err  error
		code string
	}{
		{errVectorCount, "vector_count"},
		{errVectorDimensions, "vector_dimensions"},
		{errVectorNonfinite, "vector_nonfinite"},
		{errVectorZero, "vector_zero_cosine"},
		{errVectorNorm, "vector_norm"},
		{errEmbedding, "embedding_unavailable_or_failed"},
		{errOversized, "oversized_source"},
		{context.Canceled, "cancelled"},
		{context.DeadlineExceeded, "deadline_exceeded"},
		{model.ErrDenied, "denied"},
		{model.ErrConflict, "snapshot_changed"},
	} {
		if errors.Is(err, pair.err) {
			return pair.code
		}
	}
	return "index_operation_failed"
}
