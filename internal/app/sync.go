package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/source"
	"aluna/minerva/storage"
)

const maxPollJSONLBytes = 100 << 20

// SyncOnce checks the explicitly selected files and commits each changed file
// separately. A broken input cannot starve the remaining sessions.
func (s *Service) SyncOnce(ctx context.Context, auth model.Auth, provider, origin, space, path string, opts model.SyncOptions) (model.ImportReceipt, error) {
	s.writes.Lock()
	defer s.writes.Unlock()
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
		files, firstErr = s.mainSessionFiles(ctx, provider, classifier, files, counts, opts.Mode == model.SyncVerify)
	}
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
			if state.Fingerprint != "empty"+version && result.Status == "empty" {
				result.Status = "unchanged"
			}
			continue
		}
		if opts.Mode == model.SyncPoll && provider != "opencode" && f.Size > maxPollJSONLBytes {
			counts.Deferred++
			continue
		}
		if state.Name == "" {
			state.Name = f.Name
		}
		state.Stamp = f.Stamp
		state.VerifiedAt = now.Unix()
		r, err := s.syncFile(ctx, store, auth, provider, origin, space, id, version, f, state, classifier)
		if err != nil {
			counts.Failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("sync %s: %w", f.Name, err)
			}
			continue
		}
		counts.Verified++
		if r.Status == string(source.SubagentSession) || r.Status == string(source.UnclassifiedSession) {
			countExcluded(counts, source.SessionClass(r.Status))
			continue
		}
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

func (s *Service) syncFile(ctx context.Context, store storage.SyncStore, auth model.Auth, provider, origin, space, id, version string, f source.SyncFile, state storage.SyncFileState, classifier source.SessionClassifier) (model.ImportReceipt, error) {
	snapshot, cleanup, err := f.Capture(ctx, state.Name)
	if err != nil {
		return model.ImportReceipt{}, err
	}
	defer cleanup()
	if classifier != nil && len(snapshot.Files) > 0 {
		path, err := snapshot.Path(snapshot.Files[0])
		if err != nil {
			return model.ImportReceipt{}, err
		}
		class, err := classifier.SessionClass(ctx, f.Path, path)
		if err != nil {
			return model.ImportReceipt{}, err
		}
		if class != source.MainSession {
			return model.ImportReceipt{Status: string(class)}, nil
		}
	}
	state.Fingerprint = snapshot.Fingerprint + version
	empty := len(snapshot.Files) == 0
	if empty {
		state.Fingerprint = "empty" + version
	}
	receipt, err := store.SyncImport(ctx, auth, space, provider, origin, id, state, func(w storage.ImportWriter) (model.ImportReceipt, error) {
		if empty {
			return model.ImportReceipt{Status: "empty", Provider: provider}, nil
		}
		return s.importSnapshot(ctx, w, auth, provider, origin, space, snapshot, true)
	})
	if empty && err == nil {
		receipt.Status = "empty"
	}
	return receipt, err
}
