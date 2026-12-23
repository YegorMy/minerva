package sqlite

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type exportRecord struct {
	Type          string              `json:"type"`
	Conversation  *model.Conversation `json:"conversation,omitempty"`
	EventID       string              `json:"event_id,omitempty"`
	Revision      int64               `json:"revision,omitempty"`
	ArtifactID    string              `json:"artifact_id,omitempty"`
	Digest        string              `json:"digest,omitempty"`
	Body          json.RawMessage     `json:"body,omitempty"`
	RawBase64     string              `json:"raw_base64,omitempty"`
	PartRawBase64 string              `json:"part_raw_base64,omitempty"`
	Belief        *model.Belief       `json:"belief,omitempty"`
	Correction    *model.Correction   `json:"correction,omitempty"`
}

// Export writes a portable, versioned JSONL package for one authorized space.
// Records stream to a private stage; raw source blobs are excluded. Use Backup
// for complete custody of the original database and blob files.
func (s *Store) Export(ctx context.Context, auth model.Auth, space, destination string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return err
	}
	if err := s.authorize(ctx, auth, space, policy.Export, ""); err != nil {
		return err
	}
	if space == "" || destination == "" {
		return model.ErrInvalid
	}

	parent := filepath.Dir(destination)
	if parent == "" {
		parent = "."
	}
	if info, err := os.Lstat(parent); err != nil {
		return err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("unsafe export destination parent")
	}
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("export destination exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	stageDir, err := os.MkdirTemp(parent, ".minerva-export-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	if err = os.Chmod(stageDir, 0700); err != nil {
		return err
	}
	tmpName := filepath.Join(stageDir, "package.jsonl")
	tmp, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
	}()
	w := bufio.NewWriter(tmp)
	write := func(v any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err = w.Write(b); err != nil {
			return err
		}
		return w.WriteByte('\n')
	}
	manifest := map[string]any{"type": "manifest", "format": "minerva-jsonl", "version": 3, "space_id": space, "raw_artifact_blobs_included": false, "reconstruction_limitations": []string{"Original SQLite database state, import metadata, and raw source artifact blobs are not included.", "Use a verified backup for complete custody."}}
	if err = write(manifest); err != nil {
		return err
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id,provider,origin,external_id,title,parent_id,active_leaf_event_id,COALESCE((SELECT workspace FROM conversation_workspace w WHERE w.conversation_id=conversations.id),'') FROM conversations WHERE space_id=? AND deleted=0 ORDER BY id`, space)
	if err != nil {
		return err
	}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			rows.Close()
			return err
		}
		c := model.Conversation{SpaceID: space}
		var ws string
		if err = rows.Scan(&c.ID, &c.Provider, &c.Origin, &c.ExternalID, &c.Title, &c.ParentID, &c.ActiveLeafEventID, &ws); err != nil {
			rows.Close()
			return err
		}
		c.Workspace = parseWorkspace(ws)
		if err = write(exportRecord{Type: "conversation", Conversation: &c}); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	// Artifact blob availability is intentionally irrelevant: event revisions are
	// canonical stored records. Event deletion/tombstones remain an absolute deny.
	rows, err = s.db.QueryContext(ctx, `SELECT e.id,r.revision,r.artifact_id,r.digest,r.body,r.raw,r.part_raw FROM events e JOIN conversations c ON c.id=e.conversation_id JOIN event_revisions r ON r.event_id=e.id WHERE c.space_id=? AND c.deleted=0 AND e.deleted=0 AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id) ORDER BY e.id,r.revision`, space)
	if err != nil {
		return err
	}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			rows.Close()
			return err
		}
		var id, artifact, digest string
		var rev int64
		var body, raw, part []byte
		if err = rows.Scan(&id, &rev, &artifact, &digest, &body, &raw, &part); err != nil {
			rows.Close()
			return err
		}
		if err = s.authorize(ctx, auth, space, policy.SourceRead, id); err != nil {
			rows.Close()
			return err
		}
		record := exportRecord{Type: "event_revision", EventID: id, Revision: rev, ArtifactID: artifact, Digest: digest, Body: json.RawMessage(body), RawBase64: base64.StdEncoding.EncodeToString(raw), PartRawBase64: base64.StdEncoding.EncodeToString(part)}
		if err = write(record); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	// Beliefs and corrections are released only after the full transitive root closure of each
	// (R1) was verified: complete within the bound, every root present and readable. A denied or
	// deleted root fails the export and nothing is published; the stage is discarded. Pages are
	// read fully before the per-object checks run because the store has one connection.
	last := ""
	for {
		ids, err := s.pageIDs(ctx, `SELECT id FROM beliefs WHERE space_id=? AND quarantined=0 AND id>? ORDER BY id LIMIT 100`, space, last)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = s.authorize(ctx, auth, space, policy.MemoryHistory, id); err != nil {
				return err
			}
			if err = s.authorizeBeliefRoots(ctx, s.db, auth, id); err != nil {
				return err
			}
			// Stream one revision at a time: the history of an ID is not bounded. The callback
			// issues no SQL, so holding the rows open on the single connection is safe.
			rows, err := s.db.QueryContext(ctx, `SELECT body FROM belief_revisions WHERE belief_id=? ORDER BY revision`, id)
			if err != nil {
				return err
			}
			for rows.Next() {
				var body []byte
				if err = rows.Scan(&body); err != nil {
					rows.Close()
					return err
				}
				var m model.Belief
				if err = json.Unmarshal(body, &m); err != nil {
					rows.Close()
					return err
				}
				if err = write(exportRecord{Type: "belief_revision", Belief: &m}); err != nil {
					rows.Close()
					return err
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		last = ids[len(ids)-1]
	}
	last = ""
	for {
		ids, err := s.pageIDs(ctx, `SELECT id FROM corrections WHERE space_id=? AND quarantined=0 AND id>? ORDER BY id LIMIT 100`, space, last)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = s.authorize(ctx, auth, space, policy.MemoryHistory, id); err != nil {
				return err
			}
			if err = s.authorizeCorrectionRoots(ctx, s.db, auth, id); err != nil {
				return err
			}
			var body []byte
			if err = s.db.QueryRowContext(ctx, `SELECT body FROM corrections WHERE id=?`, id).Scan(&body); err != nil {
				return err
			}
			var c model.Correction
			if err = json.Unmarshal(body, &c); err != nil {
				return err
			}
			if err = write(exportRecord{Type: "correction", Correction: &c}); err != nil {
				return err
			}
		}
		last = ids[len(ids)-1]
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = w.Flush(); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		closed = true
		return err
	}
	closed = true
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Link(tmpName, destination); err != nil {
		return err
	}
	d, err := os.Open(parent)
	if err == nil {
		err = d.Sync()
		_ = d.Close()
	}
	if err != nil {
		_ = os.Remove(destination)
		return err
	}
	return nil
}

// pageIDs runs a keyset page query (space, after) and returns all IDs, with the rows closed.
func (s *Store) pageIDs(ctx context.Context, q, space, after string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, q, space, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
