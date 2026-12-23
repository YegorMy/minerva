package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
	"github.com/YegorMy/minerva/storage"
)

const maxPollJSONLBytes = 100 << 20

type syncPass struct {
	*Service
	store                            storage.SyncStore
	adapter                          source.Adapter
	classifier                       source.SessionClassifier
	auth                             model.Auth
	provider, origin, space, version string
	options                          model.SyncOptions
	counts                           *model.SyncFiles
}

func (p *syncPass) reportInput(id, state, reason string) {
	if p.options.OnInput != nil {
		p.options.OnInput(id, state, reason)
	}
}

// SyncOnce checks the explicitly selected files and commits each changed file
// separately. A broken input cannot starve the remaining sessions.
func (s *Service) SyncOnce(ctx context.Context, auth model.Auth, provider, origin, space, path string, opts model.SyncOptions) (model.ImportReceipt, error) {
	if err := s.writes.Acquire(ctx, 1); err != nil {
		return model.ImportReceipt{}, err
	}
	defer s.writes.Release(1)
	store, ok := s.Repo.(storage.SyncStore)
	if !ok {
		return model.ImportReceipt{}, fmt.Errorf("storage does not support atomic sync")
	}
	a, err := s.Adapter(provider)
	if err != nil {
		return model.ImportReceipt{}, err
	}
	versioned, ok := a.(interface{ Version() string })
	if !ok {
		return model.ImportReceipt{}, fmt.Errorf("sync requires a versioned adapter")
	}
	version := ";adapter=" + versioned.Version()
	var classifier source.SessionClassifier
	if opts.MainSessionsOnly {
		classifier, ok = a.(source.SessionClassifier)
		if !ok {
			return model.ImportReceipt{}, fmt.Errorf("main session selection unsupported for %s", provider)
		}
	}
	files, warnings, err := source.SelectSync(ctx, path, provider)
	if err != nil {
		return model.ImportReceipt{}, err
	}
	states, err := store.SyncFiles(ctx, auth, space, provider, origin)
	if err != nil {
		return model.ImportReceipt{}, err
	}
	counts := &model.SyncFiles{Selected: len(files)}
	result := model.ImportReceipt{Provider: provider, Status: "empty", Files: counts, Warnings: len(warnings)}
	var firstErr error
	if classifier != nil {
		files, firstErr = s.mainSessionFiles(ctx, provider, classifier, files, counts, opts)
	}
	pass := syncPass{Service: s, store: store, adapter: a, classifier: classifier, auth: auth, provider: provider, origin: origin, space: space, version: version, options: opts, counts: counts}
	_, resumable := a.(source.JSONLParser)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			result.Status = "partial"
			return result, err
		}
		id := Identity("sync-file", f.Path)
		state := states[id]
		now := time.Now()
		age := now.Sub(time.Unix(state.VerifiedAt, 0))
		canSkip := opts.Mode == model.SyncPoll || (opts.Mode == model.SyncManual && age >= 0 && age < 24*time.Hour)
		if canSkip && state.Stamp == f.Stamp && strings.HasSuffix(state.Fingerprint, version) {
			counts.Skipped++
			pass.reportInput(id, "completed", "current_stamp")
			if state.Fingerprint != "empty"+version && result.Status == "empty" {
				result.Status = "unchanged"
			}
			continue
		}
		next := state
		if next.Name == "" {
			next.Name = f.Name
		}
		next.Stamp = f.Stamp
		next.VerifiedAt = now.Unix()
		var r model.ImportReceipt
		if resumable {
			r, err = pass.syncJSONL(ctx, id, f, state, next)
		} else {
			if opts.Mode == model.SyncPoll && provider != "opencode" && f.Size > maxPollJSONLBytes {
				counts.Deferred++
				continue
			}
			r, err = pass.syncFile(ctx, id, f, state, next)
		}
		if errors.Is(err, source.ErrSegmentBudget) {
			reason := "record_exceeds_chunk"
			if state.ErasedPrefixEnd != 0 {
				reason = "erased_prefix_verification"
			}
			pass.reportInput(id, "deferred", reason)
			counts.Deferred++
			continue
		}
		if err != nil {
			counts.Failed++
			if errors.Is(err, errDeletedPrefixChanged) {
				counts.DeletedPrefixChanged++
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("sync %s: %w", f.Name, err)
			}
			continue
		}
		if r.Status == string(source.SubagentSession) || r.Status == string(source.UnclassifiedSession) {
			countExcluded(counts, source.SessionClass(r.Status))
			continue
		}
		counts.Verified++
		if r.Status == "empty" {
			continue
		}
		if result.Status == "empty" {
			result.Status = "unchanged"
		}
		if r.Status != "completed" {
			continue
		}
		counts.Imported++
		result.Status = "completed"
		result.RunID = r.RunID
		result.Created += r.Created
		result.Revised += r.Revised
		result.Unchanged += r.Unchanged
		result.Warnings += r.Warnings
		if r.TextCoverage != nil {
			if result.TextCoverage == nil {
				result.TextCoverage = &model.TextCoverage{}
			}
			result.TextCoverage.Add(*r.TextCoverage)
		}
	}
	if counts.Imported != 1 {
		result.RunID = ""
	}
	if (counts.Deferred > 0 || counts.Unclassified > 0) && counts.Imported == 0 {
		result.Status = "deferred"
	}
	if firstErr != nil {
		result.Status = "partial"
	}
	return result, firstErr
}

func (p *syncPass) syncFile(ctx context.Context, id string, f source.SyncFile, previous, state storage.SyncFileState) (model.ImportReceipt, error) {
	snapshot, cleanup, err := f.Capture(ctx, state.Name)
	if err != nil {
		return model.ImportReceipt{}, err
	}
	defer cleanup()
	if p.classifier != nil && len(snapshot.Files) > 0 {
		class, err := frozenClass(ctx, p.classifier, f, snapshot)
		if err != nil {
			return model.ImportReceipt{}, err
		}
		if class != source.MainSession {
			return model.ImportReceipt{Status: string(class)}, nil
		}
	}
	state.Fingerprint = snapshot.Fingerprint + p.version
	empty := len(snapshot.Files) == 0
	if empty {
		state.Fingerprint = "empty" + p.version
	}
	receipt, err := p.store.SyncImport(ctx, p.auth, p.space, p.provider, p.origin, id, previous, &state, false, func(w storage.ImportWriter) (model.ImportReceipt, error) {
		if empty {
			return model.ImportReceipt{Status: "empty", Provider: p.provider}, nil
		}
		return p.importSnapshot(ctx, w, p.auth, p.provider, p.origin, p.space, snapshot, true, nil)
	})
	if empty && err == nil {
		receipt.Status = "empty"
	}
	return receipt, err
}
