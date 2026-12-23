package ownersocket

import (
	"context"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/model"
)

var ErrUnknownOperation = errors.New("Minerva owner: unknown operation")
var ErrUnavailable = errors.New("Minerva owner unavailable")

var wireErrors = []struct {
	err  error
	code string
}{
	{model.ErrDenied, "denied"},
	{model.ErrDeleted, "deleted"},
	{model.ErrNotFound, "not_found"},
	{model.ErrAreaCursor, "area_cursor"},
	{model.ErrInvalid, "invalid"},
	{model.ErrRequestReused, "request_reused"},
	{model.ErrConflict, "conflict"},
	{ErrUnknownOperation, "unknown_operation"},
	{ErrUnavailable, "unavailable"},
	{context.Canceled, "canceled"},
	{context.DeadlineExceeded, "timeout"},
}

func ErrorCode(err error) string {
	for _, e := range wireErrors {
		if errors.Is(err, e.err) {
			return e.code
		}
	}
	return "failed"
}
func ErrorForCode(code string) error {
	for _, e := range wireErrors {
		if code == e.code {
			return e.err
		}
	}
	return fmt.Errorf("Minerva owner: %s", code)
}
