package storage

import (
	"context"
	"sync"
)

// SourceReuse lets one operation (batch prepare/submit/collect or a job snapshot) reuse
// per-conversation source reads and immutable capture sets. It lives only in the
// ctx it was made for, never across operations or processes. A holder keeps ONE entry per kind (the
// conversation being processed) and must re-validate it against current store
// state before every reuse. Immutable sets are keyed by their exact content hash;
// capture ownership and source access are checked separately on every load.
type SourceReuse struct {
	mu sync.Mutex
	m  map[string]reuseEntry
}

type reuseEntry struct{ key, val any }

type sourceReuseKey struct{}

// WithSourceReuse returns a ctx carrying a fresh reuse scope. An existing one is kept.
// Holders still validate entries against the current store snapshot before reuse.
func WithSourceReuse(ctx context.Context) context.Context {
	if SourceReuseFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, sourceReuseKey{}, &SourceReuse{m: map[string]reuseEntry{}})
}

// SourceReuseFrom returns the scope of ctx, or nil when there is none.
func SourceReuseFrom(ctx context.Context) *SourceReuse {
	r, _ := ctx.Value(sourceReuseKey{}).(*SourceReuse)
	return r
}

// Get returns the entry of kind when it was stored under key.
func (r *SourceReuse) Get(kind string, key any) (any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.m[kind]
	if !ok || e.key != key {
		return nil, false
	}
	return e.val, true
}

// Put replaces the entry of kind.
func (r *SourceReuse) Put(kind string, key, val any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[kind] = reuseEntry{key, val}
}
