// Package projection builds G3 source-only stores: a deterministic, verbatim projection of
// selected conversations of a Minerva snapshot into a NEW empty store, plus a manifest and a
// verifier. It never opens the snapshot through storage.Open and never calls a model.
package projection

import "errors"

// Error is a coded refusal. Messages never contain conversation content.
type Error struct{ Code string }

func (e *Error) Error() string { return "refused: " + e.Code }

func refuse(code string) error { return &Error{Code: code} }

// Code returns the refusal code of err, or "" when err is not a coded refusal.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
