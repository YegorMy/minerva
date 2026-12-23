package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// MemoryStatus inspects only the ancestry of one tip. Older stores already
// retain the native compact records, including ones omitted from visible text.
func (s *Store) MemoryStatus(ctx context.Context, auth model.Auth, r model.MemoryStatusRequest) (model.MemoryStatus, error) {
	return s.memoryStatus(ctx, auth, r, 32*1024)
}

func (s *Store) memoryStatus(ctx context.Context, auth model.Auth, r model.MemoryStatusRequest, maxAncestors int) (model.MemoryStatus, error) {
	if err := r.Validate(); err != nil {
		return model.MemoryStatus{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return model.MemoryStatus{}, err
	}
	if _, err := s.sourceScope(ctx, s.db, auth, r.SpaceID, model.SourceScope{ConversationID: r.ConversationID}); err != nil {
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
			if id == r.LeafID {
				return nil, model.ErrDeleted
			}
			return nil, nil // A missing ancestor or reported endpoint is a gap.
		}
		return &model.SourceRef{EventID: id, Revision: rev}, nil
	}

	status := model.MemoryStatus{ConversationID: r.ConversationID, Scope: "branch", Accuracy: "unknown", Reason: "no_leaf"}
	id := selected
	if r.LeafID != "" {
		id = r.LeafID
	}
	if id != "" {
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
	if !supported {
		status.Reason = "unsupported_provider"
		return status, nil
	}
	segment, err := s.scanContextBranch(ctx, auth, r, provider, maxAncestors, &status)
	if err != nil {
		return model.MemoryStatus{}, err
	}
	if segment != nil {
		status.Preserved, err = segment.resolve(func(uuid string) (*model.SourceRef, error) {
			if uuid == "" {
				return nil, nil
			}
			return head(app.EventID(r.SpaceID, provider, origin, external, "claude:event:"+uuid))
		})
		if err != nil {
			return model.MemoryStatus{}, err
		}
	}
	return status, nil
}

// The recursive term looks up each parent by primary key. Keep only the link
// and revision in the recursion queue. The outer query streams observations
// until the first compact, without sorting or loading the conversation.
const contextBranchSQL = `WITH RECURSIVE edge(id,rev,parent) AS NOT MATERIALIZED (
 SELECT e.id,e.current_revision,COALESCE(json_extract(v.body,'$.parent_id'),'')
 FROM events e JOIN event_revisions v ON v.event_id=e.id AND v.revision=e.current_revision
 WHERE e.conversation_id=?2 AND e.deleted=0 AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id)
), branch(id,rev,parent,depth) AS (
 SELECT id,rev,parent,1 FROM edge WHERE id=?1
 UNION ALL
 SELECT e.id,e.rev,e.parent,b.depth+1 FROM branch b CROSS JOIN edge e ON e.id=b.parent WHERE b.depth<?3
) SELECT b.id,b.rev,b.parent,json_extract(v.body,'$.kind'),
 CASE WHEN (?4='claude' AND json_extract(v.body,'$.kind') IN ('system','user','subagent'))
        OR (?4='codex' AND json_extract(v.body,'$.kind')='subagent') THEN v.raw END,
 CASE WHEN ?4='opencode' THEN ` + openCodeCompactionPart + ` ELSE 0 END
 FROM branch b CROSS JOIN event_revisions v ON v.event_id=b.id AND v.revision=b.rev`

func (s *Store) scanContextBranch(ctx context.Context, auth model.Auth, r model.MemoryStatusRequest, provider string, limit int, status *model.MemoryStatus) (*reportedSegment, error) {
	rows, err := s.db.QueryContext(ctx, contextBranchSQL, status.Leaf.EventID, r.ConversationID, limit, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parent string
	seen := map[string]bool{}
	for rows.Next() {
		var ref model.SourceRef
		var eventKind string
		var raw []byte
		var partMarker bool
		if err := rows.Scan(&ref.EventID, &ref.Revision, &parent, &eventKind, &raw, &partMarker); err != nil {
			return nil, err
		}
		if seen[ref.EventID] {
			return nil, model.ErrConflict
		}
		seen[ref.EventID] = true
		if err := s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, ref.EventID); err != nil {
			return nil, err
		}
		kind, segment := compactMarker(provider, eventKind, raw, partMarker)
		if kind != "" && kind != "compact_summary" {
			status.Accuracy, status.Reason, status.Boundary = "partial", kind, &ref
			return segment, nil
		}
		// Only the summary's immediate parent can be its matching boundary.
		if status.Summary != nil {
			return nil, nil
		}
		if kind == "compact_summary" {
			status.Accuracy, status.Reason, status.Summary = "partial", kind, &ref
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if status.Summary == nil {
		switch {
		case parent == "":
			status.Reason = "no_marker"
		case len(seen) == limit:
			status.Reason = "scan_limit"
		default:
			status.Reason = "ancestry_gap"
		}
	}
	return nil, nil
}

func compactMarker(provider, eventKind string, raw []byte, partMarker bool) (string, *reportedSegment) {
	switch provider {
	case "claude":
		return claudeCompactMarker(raw)
	case "codex":
		if eventKind == "subagent" {
			var native struct{ Type string }
			if json.Unmarshal(raw, &native) == nil {
				eventKind = native.Type
			}
		}
		if eventKind == "compacted" {
			return "compacted", nil
		}
	case "opencode":
		if partMarker {
			return "compaction_part", nil
		}
	}
	return "", nil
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
	if status.Boundary != nil {
		status.Accuracy, status.Reason = "partial", "compaction_part"
	}
	return status, nil
}
