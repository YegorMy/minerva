// Package settingsio shares bounded, strict JSON settings input between product adapters.
package settingsio

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
)

// MaxFileBytes bounds each settings file.
const MaxFileBytes = 64 << 10

type settings interface{ Validate() error }

// Read loads a regular file, then decodes and validates it. invalid preserves each
// caller's error prefix and sentinel; it is never given source text or a path.
func Read[T settings](path string, invalid func(string, ...any) error) (T, error) {
	var zero T
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return zero, invalid("must be a readable regular JSON file")
	}
	f, err := os.Open(path)
	if err != nil {
		return zero, invalid("cannot open file")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return zero, invalid("cannot read file")
	}
	return Parse[T](b, invalid)
}

// Parse accepts exactly one bounded object with known fields, then calls the
// settings type's existing validator. Any failure returns its zero value.
func Parse[T settings](b []byte, invalid func(string, ...any) error) (T, error) {
	var zero, s T
	if len(b) > MaxFileBytes {
		return zero, invalid("exceeds 64 KiB")
	}
	if t := bytes.TrimSpace(b); len(t) == 0 || t[0] != '{' {
		return zero, invalid("must be one JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return zero, invalid("invalid JSON object or unknown field")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return zero, invalid("unexpected trailing JSON")
	}
	if err := s.Validate(); err != nil {
		return zero, err
	}
	return s, nil
}
