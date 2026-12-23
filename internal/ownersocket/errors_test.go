package ownersocket

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestWireErrors(t *testing.T) {
	for _, e := range []error{model.ErrConflict, model.ErrInvalid, model.ErrDenied, model.ErrDeleted, model.ErrNotFound, context.DeadlineExceeded, context.Canceled} {
		if !errors.Is(ErrorForCode(ErrorCode(e)), e) {
			t.Fatal(e)
		}
	}
	if !strings.Contains(ErrorForCode("incompatible_owner").Error(), "incompatible_owner") {
		t.Fatal("lost owner error")
	}
}
