package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"aluna/minerva/model"
	"aluna/minerva/source"
	"aluna/minerva/storage"
)

// The byte cursor and provider state always describe the same committed LF.
type jsonlCursor struct {
	Prefix   source.JSONLPrefix
	Position source.JSONLPosition
	Class    source.SessionClass
}

func (p *syncPass) syncJSONL(ctx context.Context, id string, f source.SyncFile, previous, next storage.SyncFileState) (model.ImportReceipt, error) {
	var cursor jsonlCursor
	var prior *source.JSONLPrefix
	if previous.HasCursor && strings.HasSuffix(previous.Fingerprint, p.version) {
		raw, err := p.store.SyncCursor(ctx, p.auth, p.space, p.provider, p.origin, id)
		if err != nil {
			return model.ImportReceipt{}, err
		}
		parser, ok := p.adapter.(source.JSONLParser)
		if ok && json.Unmarshal(raw, &cursor) == nil && (cursor.Prefix.End == 0 || parser.ValidJSONLPosition(cursor.Position)) {
			if !p.options.MainSessionsOnly || cursor.Class == source.MainSession {
				prior = &cursor.Prefix
			}
		}
	}
	var seg source.JSONLSegment
	var close func()
	var err error
	if p.options.Mode == model.SyncPoll {
		seg, close, err = f.CaptureJSONLBounded(ctx, next.Name, prior, false, maxPollJSONLBytes)
	} else {
		seg, close, err = f.CaptureJSONL(ctx, next.Name, prior, true)
	}
	if err != nil {
		return model.ImportReceipt{}, err
	}
	defer close()
	captured := seg.Prefix.End - seg.Start
	// All current built-in JSONL adapters provide classification. The all-files
	// path can still index legacy rollouts with unrecognized headers.
	if seg.Start == 0 {
		cursor.Position = source.JSONLPosition{}
		cursor.Class = source.UnclassifiedSession
		if classifier, ok := p.adapter.(source.SessionClassifier); ok {
			cursor.Class, err = frozenClass(ctx, classifier, f, seg.Snapshot)
			if err != nil {
				return model.ImportReceipt{}, err
			}
		}
	}
	if p.options.MainSessionsOnly && cursor.Class != source.MainSession {
		return model.ImportReceipt{Status: string(cursor.Class)}, nil
	}
	// Digest of the logical completed prefix for idempotency. The run and its
	// raw artifact refer to the actual segment, including its original offset.
	next.Fingerprint = "jsonl:" + seg.Prefix.SHA256 + p.version
	if seg.Prefix.End == 0 {
		next.Fingerprint = "empty" + p.version
	}
	seg.Snapshot.ByteStart = seg.Start
	if seg.Start > 0 {
		seg.Snapshot.JSONL = &cursor.Position
	}
	force := seg.Replay || prior == nil && previous.Fingerprint != ""
	cursor.Prefix = seg.Prefix
	// An unfinished tail or a nightly audit may update seen size and inode
	// without parsing any records. Persist that observation atomically too.
	if captured == 0 {
		next.Cursor, err = json.Marshal(cursor)
		if err != nil {
			return model.ImportReceipt{}, err
		}
	}
	receipt, err := p.store.SyncImport(ctx, p.auth, p.space, p.provider, p.origin, id, previous, &next, force, func(w storage.ImportWriter) (model.ImportReceipt, error) {
		r := model.ImportReceipt{Provider: p.provider, Status: "empty"}
		if captured > 0 {
			next.ArtifactID = Identity("art", p.space, seg.Snapshot.Files[0].SHA256)
			var position source.JSONLPosition
			var importErr error
			r, importErr = p.importSnapshot(ctx, w, p.auth, p.provider, p.origin, p.space, seg.Snapshot, true, &position)
			if importErr != nil {
				return r, importErr
			}
			cursor.Position = position
		}
		b, err := json.Marshal(cursor)
		if err != nil {
			return r, fmt.Errorf("encode JSONL cursor: %w", err)
		}
		next.Cursor = b
		return r, nil
	})
	if err != nil {
		return model.ImportReceipt{}, err
	}
	if seg.Prefix.End == 0 {
		receipt.Status = "empty"
	}
	p.counts.JSONLBytes += captured
	if seg.Replay || prior == nil && previous.HasCursor {
		p.counts.Replayed++
	} else if seg.Start > 0 && captured > 0 {
		p.counts.Appended++
	}
	return receipt, nil
}

// Use the physical source path for structural classification and the immutable
// snapshot for content classification. An empty Codex capture has no header.
func frozenClass(ctx context.Context, classifier source.SessionClassifier, f source.SyncFile, snap source.Snapshot) (source.SessionClass, error) {
	path := ""
	if len(snap.Files) > 0 {
		var err error
		path, err = snap.Path(snap.Files[0])
		if err != nil {
			return "", err
		}
	}
	return classifier.SessionClass(ctx, f.Path, path)
}
