package main

import (
	"context"
	"errors"
	"log"
	"time"

	"aluna/minerva"
	"aluna/minerva/internal/adapters/aluna"
	"aluna/minerva/internal/ownertrace"
	"aluna/minerva/model"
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
	reportInput    func(string, string, string)
	journalFailed  bool
	nextIndexCheck time.Time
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
}
