package main

import (
	"context"
	"log"

	"aluna/minerva"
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

func pollOwner(ctx context.Context, svc *minerva.Service, o commandOptions, logger *log.Logger, report func(string, string, string)) {
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	for _, source := range []struct{ provider, root string }{{"claude", o.claudeRoot}, {"codex", o.codexRoot}, {"aluna", o.alunaRoot}} {
		if source.root == "" || ctx.Err() != nil {
			continue
		}
		rec, err := svc.SyncOnceWithOptions(ctx, auth, source.provider, o.origin, o.space, source.root, model.SyncOptions{Mode: model.SyncPoll, MainSessionsOnly: source.provider != "aluna", OnInput: report})
		if err != nil {
			logger.Printf("%s poll: %s", source.provider, readErrorCode(err))
		} else if o.progress != "never" && (rec.Created+rec.Revised+rec.Warnings > 0 || rec.Status == "deferred") {
			logger.Printf("%s poll: %s, created=%d revised=%d warnings=%d", source.provider, rec.Status, rec.Created, rec.Revised, rec.Warnings)
		}
	}
	if ctx.Err() != nil {
		return
	}
	// An earlier pass may have committed its file cursors before publishing both indexes.
	o.incremental = true
	rec, err := runEvidenceBuild(ctx, svc, auth, o, nil, nil)
	for _, gen := range rec.Generations {
		if !gen.Unchanged && o.progress != "never" {
			logger.Printf("%s index ready, elapsed_ms=%d", gen.Kind, gen.ElapsedMS)
		}
	}
	if err != nil {
		logger.Printf("evidence build: %s", readErrorCode(err))
	}
}
