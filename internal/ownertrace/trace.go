// Package ownertrace measures an individual owner operation. Only the socket
// owner and its poll worker install a trace. No request payload enters a trace.
package ownertrace

import (
	"context"
	"log"
	"sync"
	"time"
)

type traceKey struct{}
type pollLoggerKey struct{}

// Stage transitions and final reporting belong to the calling goroutine. A
// concurrent branch reports its own wall time through Branch. mu guards the
// totals both may touch.
type Trace struct {
	mu           sync.Mutex
	start, since time.Time
	stage        string
	elapsed      map[string]time.Duration
	wait, held   time.Duration
	calls        int64  // -1 means the adapter did not report a count
	tokens       int64  // -1 means the adapter did not report a count
	docs         int    // documents sent to the reranker
	detail       string // why ranking did not finish ok
	failedStage  string // the stage that was running at that point
	dense        string // which source answered the dense search: ram or sql
	logger       *log.Logger
	index        string
}

func From(ctx context.Context) *Trace {
	t, _ := ctx.Value(traceKey{}).(*Trace)
	return t
}

func StartSearch(ctx context.Context) (context.Context, *Trace) {
	now := time.Now()
	t := &Trace{start: now, since: now, stage: "prepare", elapsed: make(map[string]time.Duration), dense: "none", detail: "none", failedStage: "none"}
	return context.WithValue(ctx, traceKey{}, t), t
}

func (t *Trace) Stage(name string) {
	if t != nil {
		now := time.Now()
		t.mu.Lock()
		t.elapsed[t.stage] += now.Sub(t.since)
		t.stage, t.since = name, now
		t.mu.Unlock()
	}
}

// Branch times a stage that runs beside the calling goroutine's stages; the
// returned func records its wall time. Branch time is not part of any Stage.
func (t *Trace) Branch(name string) func() {
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		d := time.Since(start)
		t.mu.Lock()
		t.elapsed[name] += d
		t.mu.Unlock()
	}
}

// DenseSource records whether the dense search ran on the owner's RAM matrix ("ram") or SQL ("sql").
func (t *Trace) DenseSource(source string) {
	if t != nil {
		t.mu.Lock()
		t.dense = source
		t.mu.Unlock()
	}
}

// Reranked records a reranker call: the documents sent and the usage the adapter reported.
func (t *Trace) Reranked(docs int, calls, tokens *int64) {
	if t != nil {
		t.mu.Lock()
		t.docs, t.calls, t.tokens = docs, reported(calls), reported(tokens)
		t.mu.Unlock()
	}
}

func reported(n *int64) int64 {
	if n == nil {
		return -1
	}
	return *n
}

// Failed records a reason code and the stage running now; call it before moving on.
func (t *Trace) Failed(detail string) {
	if t != nil {
		t.mu.Lock()
		t.detail, t.failedStage = detail, t.stage
		t.mu.Unlock()
	}
}

func (t *Trace) Lock(mu *sync.Mutex) func() {
	if t == nil {
		mu.Lock()
		return mu.Unlock
	}
	before := time.Now()
	mu.Lock()
	acquired := time.Now()
	t.mu.Lock()
	t.wait += acquired.Sub(before)
	t.mu.Unlock()
	return func() {
		held := time.Since(acquired)
		t.mu.Lock()
		t.held += held
		t.mu.Unlock()
		mu.Unlock()
	}
}

func (t *Trace) SearchDone(logger *log.Logger, id, status string) {
	end := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.elapsed[t.stage] += end.Sub(t.since)
	logger.Printf("search recall_id=%s start=%s end=%s total_ms=%d status=%s stage=%s prepare_ms=%d query_embed_ms=%d dense_ms=%d lexical_ms=%d filter_ms=%d rerank_ms=%d rerank_http_calls=%d final_quotes_ms=%d mu_wait_ms=%d lexical_wait_ms=%d scan_wait_lexical_ms=%d scan_wait_dense_ms=%d owner_ram_ms=%d dense_source=%s detail=%s failed_stage=%s rerank_docs=%d rerank_tokens=%d",
		id, utc(t.start), utc(end), end.Sub(t.start).Milliseconds(), status, t.stage, t.elapsed["prepare"].Milliseconds(),
		t.elapsed["query_embed"].Milliseconds(), t.elapsed["dense"].Milliseconds(), t.elapsed["lexical"].Milliseconds(),
		t.elapsed["filter"].Milliseconds(), t.elapsed["rerank"].Milliseconds(), t.calls, t.elapsed["final_quotes"].Milliseconds(), t.wait.Milliseconds(), t.elapsed["lexical_wait"].Milliseconds(),
		t.elapsed["scan_wait_lexical"].Milliseconds(), t.elapsed["scan_wait_dense"].Milliseconds(), t.elapsed["owner_ram"].Milliseconds(), t.dense,
		t.detail, t.failedStage, t.docs, t.tokens)
}

func utc(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func WithPollLogger(ctx context.Context, logger *log.Logger) context.Context {
	return context.WithValue(ctx, pollLoggerKey{}, logger)
}

func PollStampOnly(ctx context.Context, bytes int64, elapsed time.Duration, match bool) {
	if logger, _ := ctx.Value(pollLoggerKey{}).(*log.Logger); logger != nil {
		logger.Printf("poll stamp_only bytes=%d hash_ms=%d match=%t", bytes, elapsed.Milliseconds(), match)
	}
}

// Each poll phase has a separate context so lock time is counted only once.
func StartPoll(ctx context.Context, stage, index string) (context.Context, *Trace) {
	logger, _ := ctx.Value(pollLoggerKey{}).(*log.Logger)
	if logger == nil {
		return ctx, nil
	}
	t := &Trace{start: time.Now(), stage: stage, index: index, logger: logger}
	return context.WithValue(ctx, traceKey{}, t), t
}

func (t *Trace) PollDone(docs int64, err error) {
	if t == nil {
		return
	}
	end := time.Now()
	status := "ok"
	if err != nil {
		status = "error"
	}
	t.logger.Printf("poll stage=%s index=%s start=%s end=%s total_ms=%d docs=%d mu_held_ms=%d status=%s",
		t.stage, t.index, utc(t.start), utc(end), end.Sub(t.start).Milliseconds(), docs, t.held.Milliseconds(), status)
}
