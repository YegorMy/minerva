package sqlite

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"aluna/minerva/model"
	"aluna/minerva/policy"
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
	manifest := map[string]any{"type": "manifest", "format": "minerva-jsonl", "version": 2, "space_id": space, "raw_artifact_blobs_included": false, "reconstruction_limitations": []string{"Original SQLite database state, import metadata, and raw source artifact blobs are not included.", "Use a verified backup for complete custody."}}
	if err = write(manifest); err != nil {
		return err
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id,provider,origin,external_id,title,parent_id,active_leaf_event_id FROM conversations WHERE space_id=? AND deleted=0 ORDER BY id`, space)
	if err != nil {
		return err
	}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			rows.Close()
			return err
		}
		c := model.Conversation{SpaceID: space}
		if err = rows.Scan(&c.ID, &c.Provider, &c.Origin, &c.ExternalID, &c.Title, &c.ParentID, &c.ActiveLeafEventID); err != nil {
			rows.Close()
			return err
		}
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

	// Stream and authorize every provenance ref in a single pass before any
	// memory body can be emitted. No nested query runs while Rows owns the sole
	// SQLite connection, and no corpus-sized IDs/ref arrays are built.
	refs, err := s.db.QueryContext(ctx, `SELECT DISTINCT i.id,mr.event_id,CASE WHEN c.space_id=? AND c.deleted=0 AND e.deleted=0 AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id) THEN 1 ELSE 0 END FROM beliefs i JOIN belief_evidence mr ON mr.belief_id=i.id LEFT JOIN events e ON e.id=mr.event_id LEFT JOIN conversations c ON c.id=e.conversation_id WHERE i.space_id=? AND i.quarantined=0 ORDER BY i.id,mr.event_id`, space, space)
	if err != nil {
		return err
	}
	for refs.Next() {
		if err = ctx.Err(); err != nil {
			refs.Close()
			return err
		}
		var memoryID, eventID string
		var live int
		if err = refs.Scan(&memoryID, &eventID, &live); err != nil {
			refs.Close()
			return err
		}
		if err = s.authorize(ctx, auth, space, policy.MemoryHistory, memoryID); err != nil {
			refs.Close()
			return err
		}
		if live == 0 {
			refs.Close()
			return model.ErrDeleted
		}
		if err = s.authorize(ctx, auth, space, policy.SourceRead, eventID); err != nil {
			refs.Close()
			return err
		}
	}
	err = refs.Err()
	refs.Close()
	if err != nil {
		return err
	}

	memories, err := s.db.QueryContext(ctx, `SELECT mr.belief_id,mr.revision,mr.body FROM belief_revisions mr JOIN beliefs i ON i.id=mr.belief_id WHERE i.space_id=? AND i.quarantined=0 ORDER BY mr.belief_id,mr.revision`, space)
	if err != nil {
		return err
	}
	var lastMemory string
	for memories.Next() {
		if err = ctx.Err(); err != nil {
			memories.Close()
			return err
		}
		var id string
		var rev int64
		var body []byte
		if err = memories.Scan(&id, &rev, &body); err != nil {
			memories.Close()
			return err
		}
		if id != lastMemory {
			if err = s.authorize(ctx, auth, space, policy.MemoryHistory, id); err != nil {
				memories.Close()
				return err
			}
			lastMemory = id
		}
		var m model.Belief
		if err = json.Unmarshal(body, &m); err != nil {
			memories.Close()
			return err
		}
		if err = write(exportRecord{Type: "belief_revision", Belief: &m}); err != nil {
			memories.Close()
			return err
		}
	}
	err = memories.Err()
	memories.Close()
	if err != nil {
		return err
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
