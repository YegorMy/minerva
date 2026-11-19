package ownersocket

import (
	"context"
	"errors"
	"fmt"

	"aluna/minerva/model"
)

var wireErrors = []struct {
	err  error
	code string
}{{model.ErrDenied, "denied"}, {model.ErrDeleted, "deleted"}, {model.ErrNotFound, "not_found"}, {model.ErrInvalid, "invalid"}, {model.ErrConflict, "conflict"}, {context.Canceled, "canceled"}, {context.DeadlineExceeded, "timeout"}}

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
