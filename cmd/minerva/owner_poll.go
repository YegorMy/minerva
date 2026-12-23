package main

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
)

func (o commandOptions) pollEnabled() bool {
	return o.claudeRoot != "" || o.codexRoot != "" || o.alunaRoot != ""
}

// Keep only inputs with outstanding work. Normal and repeated ticks stay quiet.
func pollInputLogger(logger *log.Logger) func(string, string, string) {
	pending := make(map[string]string)
	return func(id, state, reason string) {
		old := pending[id]
		if state == "completed" || state == "excluded" {
			if old == "" {
				return
			}
			delete(pending, id)
		} else {
			if old == state {
				return
			}
			pending[id] = state
		}
		logger.Printf("input=%s state=%s reason=%s", id, state, reason)
	}
}

// One serial worker owns the journal diagnostics and the index publication deadline.
type ownerPoller struct {
	*log.Logger
	reportInput       func(string, string, string)
	journalFailed     bool
	nextIndexCheck    time.Time
	nextManifestCheck map[model.GenerationKind]time.Time
}

func (l *ownerPoller) outcome(provider string, r model.ImportReceipt, err error, verbose bool) {
	if err != nil {
		var row *aluna.RecordError
		if errors.As(err, &row) {
			if !l.journalFailed {
				l.Printf("%s poll: failed code=%s line=%d", provider, row.Code, row.Line)
			}
			l.journalFailed = true
			return
		}
		l.Printf("%s poll: %s", provider, readErrorCode(err))
		return
	}
	if provider == "aluna" && l.journalFailed {
		l.journalFailed = false
		l.Printf("aluna poll: recovered, created=%d revised=%d warnings=%d", r.Created, r.Revised, r.Warnings)
	} else if verbose && (r.Created+r.Revised+r.Warnings > 0 || r.Status == "deferred") {
		l.Printf("%s poll: %s, created=%d revised=%d warnings=%d", provider, r.Status, r.Created, r.Revised, r.Warnings)
	}
}

func (p *ownerPoller) poll(ctx context.Context, svc *minerva.Service, o commandOptions, now func() time.Time) {
	if o.progress != "never" {
		ctx = ownertrace.WithPollLogger(ctx, p.Logger)
	}
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	for _, source := range []struct{ provider, root string }{{"claude", o.claudeRoot}, {"codex", o.codexRoot}, {"aluna", o.alunaRoot}} {
		if source.root == "" || ctx.Err() != nil {
			continue
		}
		importCtx, timing := ownertrace.StartPoll(ctx, "import_"+source.provider, "none")
		rec, err := svc.SyncOnceWithOptions(importCtx, auth, source.provider, o.origin, o.space, source.root, model.SyncOptions{Mode: model.SyncPoll, MainSessionsOnly: source.provider != "aluna", OnInput: p.reportInput})
		timing.PollDone(int64(rec.Created+rec.Revised), err)
		p.outcome(source.provider, rec, err, o.progress != "never")
	}
	at := now()
	if ctx.Err() != nil || at.Before(p.nextIndexCheck) {
		return
	}
	p.nextIndexCheck = at.Add(5 * time.Minute)
	if !p.verifyManifests(ctx, svc, auth, o, at) {
		return
	}
	// An earlier pass may have committed its file cursors before publishing both indexes.
	o.incremental = true
	rec, err := runEvidenceBuild(ctx, svc, auth, o, nil, nil)
	for _, gen := range rec.Generations {
		if !gen.Unchanged && o.progress != "never" {
			p.Printf("%s index ready, elapsed_ms=%d", gen.Kind, gen.ElapsedMS)
		}
	}
	if err != nil {
		p.Printf("evidence build: %s", readErrorCode(err))
	}
	// A first build or an import can make the previously deferred audit possible.
	p.verifyManifests(ctx, svc, auth, o, at)
}

// Audit a current generation before a build could replace it. Missing indexes
// and stale epochs are retried after publication; neither is a hash mismatch.
func (p *ownerPoller) verifyManifests(ctx context.Context, svc *minerva.Service, auth model.Auth, o commandOptions, at time.Time) bool {
	if p.nextManifestCheck == nil {
		p.nextManifestCheck = make(map[model.GenerationKind]time.Time)
	}
	ok := true
	for _, kind := range []model.GenerationKind{model.GenerationLexical, model.GenerationVector} {
		if kind == model.GenerationVector && o.embeddingConfig == "" || at.Before(p.nextManifestCheck[kind]) || ctx.Err() != nil {
			continue
		}
		start := time.Now()
		docs, err := svc.VerifyEvidenceManifest(ctx, auth, o.space, kind)
		if errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrConflict) {
			continue
		}
		status := "ok"
		if err != nil {
			ok = false
			status = "ERROR_" + readErrorCode(err)
			if errors.Is(err, model.ErrManifestMismatch) {
				status = "ERROR_manifest_mismatch"
			}
		}
		p.Printf("poll stage=manifest_verify index=%s docs=%d total_ms=%d match=%t status=%s", kind, docs, time.Since(start).Milliseconds(), err == nil, status)
		p.nextManifestCheck[kind] = at.Add(24 * time.Hour)
	}
	return ok
}
