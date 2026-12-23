package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
	"github.com/YegorMy/minerva/storage"
)

// The byte cursor and provider state always describe the same committed LF.
type jsonlCursor struct {
	Prefix   source.JSONLPrefix
	Position source.JSONLPosition
	Class    source.SessionClass
}

var errDeletedPrefixChanged = fmt.Errorf("deleted prefix changed: %w", model.ErrDeleted)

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
	if previous.ErasedPrefixEnd != 0 {
		recovered, err := p.recoverErasedPrefix(ctx, f, previous)
		if err != nil {
			return model.ImportReceipt{}, err
		}
		cursor = recovered
		prior = &cursor.Prefix
	}

	var seg source.JSONLSegment
	var close func()
	var err error
	if p.options.Mode == model.SyncPoll {
		// An append can follow a racing same-size rewrite. After an unconfirmed
		// stamp, validate the old prefix once before accepting the new suffix.
		verifyAppend := previous.Stamp == "" && prior.CanCheckStamp() && f.Size > prior.End
		seg, close, err = f.CaptureJSONLBounded(ctx, next.Name, prior, previous.ErasedPrefixEnd != 0 || verifyAppend, maxPollJSONLBytes)
	} else {
		seg, close, err = f.CaptureJSONL(ctx, next.Name, prior, true)
	}
	if err != nil {
		return model.ImportReceipt{}, err
	}
	defer close()
	if previous.ErasedPrefixEnd != 0 && seg.Start != previous.ErasedPrefixEnd {
		return model.ImportReceipt{}, errDeletedPrefixChanged
	}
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
	if previous.ErasedPrefixEnd != 0 {
		next.ErasedPrefixEnd = seg.Prefix.End
	} else if captured == 0 {
		next.Cursor, err = json.Marshal(cursor)
		if err != nil {
			return model.ImportReceipt{}, err
		}
	}
	next.Stamp = seg.Stamp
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
		if next.ErasedPrefixEnd != 0 {
			return r, nil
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
	if seg.Prefix.PendingStamp != "" {
		p.counts.CatchingUp++
		p.reportInput(id, "catching_up", "chunk_limit")
	} else {
		p.reportInput(id, "completed", "caught_up")
	}
	p.counts.JSONLBytes += captured
	if seg.Replay || prior == nil && previous.HasCursor {
		p.counts.Replayed++
	} else if seg.Start > 0 && captured > 0 {
		p.counts.Appended++
	}
	return receipt, nil
}

// Reconstruct provider state transiently from the external bytes. Persisting
// the parser state or a partial SHA block here could retain erased input.
// A changed or truncated erased prefix cannot establish the append boundary.
func (p *syncPass) recoverErasedPrefix(ctx context.Context, f source.SyncFile, state storage.SyncFileState) (jsonlCursor, error) {
	var c jsonlCursor
	end := state.ErasedPrefixEnd
	if end <= 0 || end > f.Size {
		return c, errDeletedPrefixChanged
	}
	if p.options.Mode == model.SyncPoll && end > maxPollJSONLBytes {
		return c, source.ErrSegmentBudget
	}
	f.Size = end
	base, close, err := f.CaptureJSONL(ctx, state.Name, nil, true)
	if err != nil {
		return c, err
	}
	defer close()
	want, _, _ := strings.Cut(state.Fingerprint, ";adapter=")
	if base.Prefix.End != end || want != "jsonl:"+base.Prefix.SHA256 {
		return c, errDeletedPrefixChanged
	}
	c.Prefix = base.Prefix
	if classifier, ok := p.adapter.(source.SessionClassifier); ok {
		c.Class, err = frozenClass(ctx, classifier, f, base.Snapshot)
		if err != nil {
			return c, err
		}
	}
	stream, err := p.adapter.Open(ctx, base.Snapshot, source.Checkpoint{})
	if err != nil {
		return c, err
	}
	defer stream.Close()
	for {
		_, err = stream.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			return c, err
		}
	}
	reader, ok := stream.(source.JSONLStream)
	if !ok {
		return c, fmt.Errorf("adapter has no JSONL continuation")
	}
	c.Position, err = reader.JSONLPosition()
	return c, err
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
