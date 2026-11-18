package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

// MemoryStatus inspects only the ancestry of one tip. Older stores already
// retain the native compact records, including ones omitted from visible text.
func (s *Store) MemoryStatus(ctx context.Context, auth model.Auth, r model.MemoryStatusRequest) (model.MemoryStatus, error) {
	if err := r.Validate(); err != nil {
		return model.MemoryStatus{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return model.MemoryStatus{}, err
	}
	if _, err := s.sourceScope(ctx, auth, r.SpaceID, model.SourceScope{ConversationID: r.ConversationID}); err != nil {
		return model.MemoryStatus{}, err
	}
	var provider, origin, external, selected string
	err := s.db.QueryRowContext(ctx, "SELECT provider,origin,external_id,active_leaf_event_id FROM conversations WHERE id=?", r.ConversationID).
		Scan(&provider, &origin, &external, &selected)
	if err != nil {
		return model.MemoryStatus{}, err
	}
	// Resolve every returned reference against this conversation and the gate.
	// A missing parent or retained endpoint is common in partial transcripts.
	head := func(id string) (*model.SourceRef, error) {
		var rev int64
		var deleted bool
		err := s.db.QueryRowContext(ctx, "SELECT current_revision,deleted OR EXISTS(SELECT 1 FROM tombstones WHERE kind='event' AND id=e.id) FROM events e WHERE id=? AND conversation_id=?", id, r.ConversationID).Scan(&rev, &deleted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if err := s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, id); err != nil {
			return nil, err
		}
		if deleted {
			return nil, model.ErrDeleted
		}
		return &model.SourceRef{EventID: id, Revision: rev}, nil
	}

	status := model.MemoryStatus{ConversationID: r.ConversationID, Scope: "branch", Accuracy: "unknown", Reason: "no_leaf"}
	id := selected
	if r.LeafID != "" {
		id = r.LeafID
	}
	supported := provider == "claude" || provider == "codex" || provider == "opencode"
	if supported {
		unsettled, err := importUnsettled(ctx, s.db, r.SpaceID, provider, origin)
		if err != nil {
			return model.MemoryStatus{}, err
		}
		if unsettled {
			status.Reason = "import_unsettled"
			return status, nil
		}
	}
	if id == "" {
		if provider == "opencode" {
			return s.openCodeSessionStatus(ctx, r, status, head)
		}
		return status, nil
	}
	status.Leaf, err = head(id)
	if err != nil {
		return model.MemoryStatus{}, err
	}
	if status.Leaf == nil {
		if r.LeafID != "" {
			return model.MemoryStatus{}, missingFor(auth)
		}
		status.Reason = "ancestry_gap"
		return status, nil
	}
	if !supported {
		status.Reason = "unsupported_provider"
		return status, nil
	}
	ref := status.Leaf
	seen := map[string]bool{}
	for ref != nil && len(seen) < 512 {
		if seen[ref.EventID] {
			return model.MemoryStatus{}, model.ErrConflict
		}
		seen[ref.EventID] = true
		parent, kind, segment, err := s.branchMarker(ctx, provider, *ref)
		if err != nil {
			return model.MemoryStatus{}, err
		}
		if kind != "" && kind != "compact_summary" {
			status.Accuracy, status.Reason, status.Boundary = "partial", kind, ref
			if segment != nil {
				resolve := func(uuid string) (*model.SourceRef, error) {
					if uuid == "" {
						return nil, nil
					}
					return head(app.EventID(r.SpaceID, provider, origin, external, "claude:event:"+uuid))
				}
				status.Preserved, err = segment.resolve(resolve)
				if err != nil {
					return model.MemoryStatus{}, err
				}
			}
			return status, nil
		}
		// Only the summary's immediate parent can be its matching boundary.
		if status.Summary != nil {
			return status, nil
		}
		if kind == "compact_summary" {
			status.Accuracy, status.Reason, status.Summary = "partial", kind, ref
		}
		if parent == "" {
			if status.Summary == nil {
				status.Reason = "no_marker"
			}
			return status, nil
		}
		ref, err = head(parent)
		if err != nil {
			return model.MemoryStatus{}, err
		}
	}
	if status.Summary == nil {
		status.Reason = "scan_limit"
		if ref == nil {
			status.Reason = "ancestry_gap"
		}
	}
	return status, nil
}

// Read the parent and native observation by primary key. Only the provider's
// control record or part discriminator matters, regardless of its message text.
func (s *Store) branchMarker(ctx context.Context, provider string, ref model.SourceRef) (parent, kind string, segment *reportedSegment, err error) {
	var eventKind string
	var raw []byte
	var partMarker bool
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(body,'$.parent_id'),''), json_extract(body,'$.kind'),
 CASE WHEN (?1='claude' AND json_extract(body,'$.kind') IN ('system','user','subagent'))
        OR (?1='codex' AND json_extract(body,'$.kind')='subagent') THEN raw END,
 CASE WHEN ?1='opencode' THEN `+openCodeCompactionPart+` ELSE 0 END FROM event_revisions WHERE event_id=?2 AND revision=?3`,
		provider, ref.EventID, ref.Revision).Scan(&parent, &eventKind, &raw, &partMarker)
	if err != nil {
		return "", "", nil, err
	}
	switch provider {
	case "claude":
		kind, segment = claudeCompactMarker(raw)
	case "codex":
		if eventKind == "subagent" {
			var native struct{ Type string }
			if json.Unmarshal(raw, &native) == nil {
				eventKind = native.Type
			}
		}
		if eventKind == "compacted" {
			kind = "compacted"
		}
	case "opencode":
		if partMarker {
			kind = "compaction_part"
		}
	}
	return parent, kind, segment, nil
}

type reportedSegment struct{ HeadUUID, AnchorUUID, TailUUID string }

func claudeCompactMarker(raw []byte) (string, *reportedSegment) {
	var record struct {
		Type, Subtype    string
		IsCompactSummary bool
		CompactMetadata  json.RawMessage
	}
	if len(raw) == 0 || json.Unmarshal(raw, &record) != nil {
		return "", nil
	}
	if record.Type == "user" && record.IsCompactSummary {
		return "compact_summary", nil
	}
	if record.Type != "system" || record.Subtype != "compact_boundary" {
		return "", nil
	}
	var meta struct{ PreservedSegment *reportedSegment }
	if json.Unmarshal(record.CompactMetadata, &meta) != nil {
		return "compact_boundary", nil
	}
	return "compact_boundary", meta.PreservedSegment
}

func (p reportedSegment) resolve(head func(string) (*model.SourceRef, error)) (*model.PreservedSegment, error) {
	var result model.PreservedSegment
	var err error
	if result.Head, err = head(p.HeadUUID); err != nil {
		return nil, err
	}
	if result.Anchor, err = head(p.AnchorUUID); err != nil {
		return nil, err
	}
	result.Tail, err = head(p.TailUUID)
	return &result, err
}

// OpenCode stores native part objects as JSON strings inside part_raw.
const openCodeCompactionPart = `EXISTS (SELECT 1 FROM json_each(part_raw) p
 WHERE CASE WHEN json_valid(p.value) THEN json_extract(p.value,'$.type')='compaction' END)`

// OpenCode supplies no selected leaf. Without an explicit tip report a session
// observation only. Limit indexed event IDs before inspecting any part bodies.
const openCodeSessionMarker = `WITH recent AS MATERIALIZED (
 SELECT id,current_revision,deleted,rowid AS pos FROM events
 WHERE conversation_id=? ORDER BY rowid DESC LIMIT 512
) SELECT recent.id FROM recent CROSS JOIN event_revisions v ON v.event_id=recent.id AND v.revision=recent.current_revision
 WHERE recent.deleted=0 AND ` + openCodeCompactionPart + ` ORDER BY recent.pos DESC LIMIT 1`

func (s *Store) openCodeSessionStatus(ctx context.Context, r model.MemoryStatusRequest, status model.MemoryStatus, head func(string) (*model.SourceRef, error)) (model.MemoryStatus, error) {
	status.Scope, status.Reason = "session", "no_marker_in_page"
	var id string
	err := s.db.QueryRowContext(ctx, openCodeSessionMarker, r.ConversationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return status, nil
	}
	if err != nil {
		return model.MemoryStatus{}, err
	}
	status.Boundary, err = head(id)
	if err != nil {
		return model.MemoryStatus{}, err
	}
	status.Accuracy, status.Reason = "partial", "compaction_part"
	return status, nil
}
