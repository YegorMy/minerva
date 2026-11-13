package hivedocs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/storage"
)

type repairReport struct {
	RunID     string   `json:"run_id,omitempty"`
	Repaired  int      `json:"repaired"`
	Unchanged int      `json:"unchanged"`
	Skipped   []string `json:"skipped_conversation_ids,omitempty"`
}

// Repair only the legacy adapter's missing links. Prove that the preserved
// sections tile one original artifact before making a new canonical revision.
// Never reread mutable source files or change source text, raw metadata or time.
func repairPaths(ctx context.Context, data, space string) (report repairReport, err error) {
	blobs, err := blobfs.New(filepath.Join(data, "blobs"))
	if err != nil {
		return report, err
	}
	repo, err := sqlite.Open(ctx, data, blobs)
	if err != nil {
		return report, err
	}
	defer repo.Close()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "minerva.db")+"?mode=ro")
	if err != nil {
		return report, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT id FROM conversations WHERE space_id=? AND provider='hivedocs' AND origin='hivedocs' AND deleted=0 ORDER BY id`, space)
	if err != nil {
		return report, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return report, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return report, err
	}
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	// Stable across a partial link repair, specific to the preserved source set.
	h := sha256.New()
	fmt.Fprintln(h, "hivedocs-path-repair/1;adapter=2", space)
	fr, e := db.QueryContext(ctx, `SELECT e.id,a.digest FROM events e JOIN conversations c ON c.id=e.conversation_id JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision JOIN artifacts a ON a.id=r.artifact_id WHERE c.space_id=? AND c.provider='hivedocs' AND c.origin='hivedocs' AND c.deleted=0 AND e.deleted=0 ORDER BY e.id`, space)
	if e != nil {
		return report, e
	}
	for fr.Next() {
		var id, digest string
		if e = fr.Scan(&id, &digest); e != nil {
			fr.Close()
			return report, e
		}
		fmt.Fprintln(h, id, digest)
	}
	e = fr.Err()
	fr.Close()
	if e != nil {
		return report, e
	}
	fingerprint := hex.EncodeToString(h.Sum(nil))
	defer func() {
		if report.RunID != "" {
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			status := "completed"
			if err != nil {
				status = "failed"
			}
			if e := repo.FinishImport(finishCtx, auth, report.RunID, space, status, len(report.Skipped)); err == nil {
				err = e
			}
		}
	}()
	for _, id := range ids {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		conv, e := repo.OpenConversation(ctx, auth, id)
		if e != nil {
			return report, e
		}
		r, e := db.QueryContext(ctx, `SELECT id FROM events WHERE conversation_id=? AND deleted=0 ORDER BY id`, id)
		if e != nil {
			return report, e
		}
		var eventIDs []string
		for r.Next() {
			var eid string
			if e = r.Scan(&eid); e != nil {
				r.Close()
				return report, e
			}
			eventIDs = append(eventIDs, eid)
		}
		e = r.Err()
		r.Close()
		if e != nil {
			return report, e
		}
		var events []model.Event
		for _, eid := range eventIDs {
			ev, e := repo.OpenEvent(ctx, auth, model.SourceRef{EventID: eid})
			if e != nil {
				return report, e
			}
			events = append(events, ev)
		}
		if len(events) == 0 {
			report.Skipped = append(report.Skipped, id)
			continue
		}
		var a storage.Artifact
		e = db.QueryRowContext(ctx, `SELECT id,space_id,digest,size,blob FROM artifacts WHERE id=? AND space_id=? AND deleted=0`, events[0].ArtifactID, space).Scan(&a.ID, &a.SpaceID, &a.Digest, &a.Size, &a.Blob)
		if e != nil {
			return report, e
		}
		ordered, ok := documentChain(events, a)
		if !ok {
			report.Skipped = append(report.Skipped, id)
			continue
		}
		changed := conv.ActiveLeafEventID != ordered[len(ordered)-1].ID
		for i := range ordered {
			parent := ""
			if i > 0 {
				parent = ordered[i-1].ID
			}
			if ordered[i].ParentID != parent {
				changed = true
			}
			ordered[i].ParentID = parent
			ordered[i].Ordinal = int64(i)
		}
		if !changed {
			report.Unchanged++
			continue
		}
		if e = repo.CheckArtifacts(ctx, auth, space, []storage.Artifact{a}); e != nil {
			return report, e
		}
		if report.RunID == "" {
			report.RunID, e = repo.BeginImport(ctx, auth, space, "hivedocs", "hivedocs", fingerprint, nil)
			if e != nil {
				return report, e
			}
		}
		// Publish the leaf with the last chunk. An interrupted repair remains
		// an unsettled import and cannot be mistaken for a complete source.
		conv.ActiveLeafEventID = ordered[len(ordered)-1].ID
		for start := 0; start < len(ordered); {
			end, bytes := start, 0
			for end < len(ordered) && end-start < 500 && bytes < 1<<20 {
				bytes += len(ordered[end].Raw) + len(ordered[end].Parts[0].Text)
				end++
			}
			batch := storage.Batch{Events: ordered[start:end]}
			if end == len(ordered) {
				batch.Conversations = []model.Conversation{conv}
			}
			if _, e = repo.CommitBatch(ctx, auth, report.RunID, space, batch); e != nil {
				return report, e
			}
			start = end
		}
		report.Repaired++
	}
	return report, nil
}

func documentChain(events []model.Event, a storage.Artifact) ([]model.Event, bool) {
	type sectionEvent struct {
		e   model.Event
		raw eventRaw
	}
	secs := make([]sectionEvent, len(events))
	for i, e := range events {
		if e.ArtifactID != a.ID || e.Role != "other" || e.Kind != "document" || len(e.Parts) != 1 || e.Parts[0].Kind != "text" || json.Unmarshal(e.Raw, &secs[i].raw) != nil {
			return nil, false
		}
		secs[i].e = e
	}
	sort.Slice(secs, func(i, j int) bool { return secs[i].raw.ByteStart < secs[j].raw.ByteStart })
	h := sha256.New()
	pos := 0
	out := make([]model.Event, len(secs))
	for i, s := range secs {
		if s.raw.ByteStart != pos || s.raw.ByteEnd <= pos || s.raw.ByteEnd-pos != len(s.e.Parts[0].Text) {
			return nil, false
		}
		fmt.Fprint(h, s.e.Parts[0].Text)
		pos = s.raw.ByteEnd
		out[i] = s.e
	}
	return out, int64(pos) == a.Size && hex.EncodeToString(h.Sum(nil)) == a.Digest
}
