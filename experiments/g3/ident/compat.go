// Package ident preserves the G3 identity API. The implementation lives in evalkit/ident.
package ident

import shared "aluna/minerva/experiments/evalkit/ident"

type SHA256 = shared.SHA256
type Code = shared.Code
type Error = shared.Error

const (
	CodeHashMismatch    = shared.CodeHashMismatch
	CodeSplitMismatch   = shared.CodeSplitMismatch
	CodeScopeMismatch   = shared.CodeScopeMismatch
	CodeDenominator     = shared.CodeDenominator
	CodeDuplicateID     = shared.CodeDuplicateID
	CodePathEscape      = shared.CodePathEscape
	CodeOversize        = shared.CodeOversize
	CodeStrictJSON      = shared.CodeStrictJSON
	CodeUnreadable      = shared.CodeUnreadable
	CodeIdentityDrift   = shared.CodeIdentityDrift
	CodeRetrievalFailed = shared.CodeRetrievalFailed
	CodePreflightSize   = shared.CodePreflightSize
	CodeProtocol        = shared.CodeProtocol
	CodeBudget          = shared.CodeBudget
	CodeLedgerSchema    = shared.CodeLedgerSchema
	CodeUsage           = shared.CodeUsage
	CodeExists          = shared.CodeExists
)

func Fail(c Code, where string) error { return shared.Fail(c, where) }
func CodeOf(err error) Code           { return shared.CodeOf(err) }
func HashBytes(b []byte) SHA256       { return shared.HashBytes(b) }
func HashArray(domain string, parts ...string) (SHA256, error) {
	return shared.HashArray(domain, parts...)
}
func ReadBounded(root, rel string, max int64) ([]byte, error) {
	return shared.ReadBounded(root, rel, max)
}
func ListDir(root, rel string) ([]string, error) { return shared.ListDir(root, rel) }
func DecodeJSON(b []byte, v any) error           { return shared.DecodeJSON(b, v) }
