// Package ident holds the shared identity primitives of experimental harnesses: sha256 identities,
// coded errors that never carry private text, and bounded, root-confined, no-follow reads.
package ident

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/runner"
)

// SHA256 is 64 lowercase hex characters.
type SHA256 string

// Code classifies a refusal. Codes and Where (a relative path or field name) are the only
// diagnostics: errors never include question, gold or conversation text.
type Code string

const (
	CodeHashMismatch    Code = "hash_mismatch"
	CodeSplitMismatch   Code = "split_mismatch"
	CodeScopeMismatch   Code = "scope_mismatch"
	CodeDenominator     Code = "denominator_mismatch"
	CodeDuplicateID     Code = "duplicate_id"
	CodePathEscape      Code = "path_escape"
	CodeOversize        Code = "oversize"
	CodeStrictJSON      Code = "strict_json"
	CodeUnreadable      Code = "unreadable"
	CodeIdentityDrift   Code = "identity_drift"
	CodeRetrievalFailed Code = "retrieval_failed"
	CodePreflightSize   Code = "preflight_oversize"
	CodeProtocol        Code = "protocol_error"
	CodeBudget          Code = "budget_blocked"
	CodeLedgerSchema    Code = "ledger_schema_mismatch"
	CodeUsage           Code = "usage"
	CodeExists          Code = "exists"
)

// Error is a coded refusal.
type Error struct {
	Code  Code
	Where string
}

func (e *Error) Error() string { return string(e.Code) + " at " + e.Where }

// Fail builds an *Error.
func Fail(c Code, where string) error { return &Error{Code: c, Where: where} }

// CodeOf returns the code of err, or "" when it is not an *Error.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// HashBytes is the sha256 of the exact bytes.
func HashBytes(b []byte) SHA256 { return SHA256(artifact.SHA256Hex(b)) }

// HashArray hashes the compact JSON array [domain, parts...]; length-prefix safe.
func HashArray(domain string, parts ...string) (SHA256, error) {
	items := make([]any, 0, len(parts)+1)
	items = append(items, domain)
	for _, p := range parts {
		items = append(items, p)
	}
	h, err := artifact.HashArray(items...)
	return SHA256(h), err
}

// Valid reports whether s is a 64-character lowercase hex string.
func (s SHA256) Valid() bool { return artifact.IsSHA256(string(s)) }

// ReadBounded reads root/rel (no symlinks, no escape, at most max bytes).
func ReadBounded(root, rel string, max int64) ([]byte, error) {
	if artifact.SafeRel(rel) != nil {
		return nil, Fail(CodePathEscape, rel)
	}
	b, err := artifact.ReadInside(root, rel, max)
	switch {
	case err == nil:
		return b, nil
	case errors.Is(err, artifact.ErrTooLarge):
		return nil, Fail(CodeOversize, rel)
	case errors.Is(err, artifact.ErrFormat):
		return nil, Fail(CodePathEscape, rel)
	default:
		return nil, Fail(CodeUnreadable, rel)
	}
}

// ListDir lists the sorted entry names of the directory root/rel (no symlinked components).
func ListDir(root, rel string) ([]string, error) {
	if artifact.SafeRel(rel) != nil {
		return nil, Fail(CodePathEscape, rel)
	}
	cur := root
	for _, el := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, el)
		if st, err := os.Lstat(cur); err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return nil, Fail(CodeUnreadable, rel)
		}
	}
	es, err := os.ReadDir(cur)
	if err != nil {
		return nil, Fail(CodeUnreadable, rel)
	}
	var out []string
	for _, e := range es {
		if e.Type()&os.ModeSymlink == 0 {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// DecodeJSON decodes one strict JSON value (UTF-8, no duplicate keys, bounded depth, no trailing
// data). Unknown fields are allowed: frozen artifacts carry more than the reader consumes.
func DecodeJSON(b []byte, v any) error {
	if runner.ValidateStrictJSON(b, artifact.MaxJSONDepth) != nil || json.Unmarshal(b, v) != nil {
		return Fail(CodeStrictJSON, "json")
	}
	return nil
}
