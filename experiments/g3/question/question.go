// Package question holds the safe, gold-free shapes that retrieval and answering may see.
// It imports no suite, gold or loader code (boundary R1).
package question

import "github.com/YegorMy/minerva/experiments/evalkit/ident"

// OpaqueID is a per-run question label assigned by a pinned deterministic order.
type OpaqueID string

// MaxQueryBytes bounds a query.
const MaxQueryBytes = 2048

// Question is everything a retriever or answerer learns about an item.
type Question struct {
	ID    OpaqueID
	Query string
}

// SuitePin is the sanitized suite identity; the only suite identity inside plans.
type SuitePin struct {
	Split                                       string
	DataFreezeSHA, SuiteSHA, ChainSHA, ScopeSHA ident.SHA256
	Denominator                                 int
}

// ScopeBinding is the frozen split scope: its file identity and the exact set of source
// conversations (store conversation ids) the split admits. Declared here, not in suite, so
// store and retrieve can verify a store without importing the Gold package.
type ScopeBinding struct {
	Split         string
	ScopeSHA      ident.SHA256
	Conversations []string // sorted, unique
}
