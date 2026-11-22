package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/policy"
)

const liveConversationMark = ` m.active=1 AND m.scope='conversation' AND ` + markIsHead + ` AND ` + markHasLiveEvidence

func findConversationTag(ctx context.Context, q querier, auth model.Auth, space, project, id, name string) (model.TaskTag, error) {
	var tag model.TaskTag
	query := "SELECT id,context_id,name,description FROM task_tags WHERE space_id=? AND context_id=?"
	var key string
	if id != "" {
		query += " AND id=?"
		key = id
	} else {
		query += " AND normalized=?"
		key = model.NormalizeContextName(name)
	}
	err := q.QueryRowContext(ctx, query, space, project, key).Scan(&tag.ID, &tag.ContextID, &tag.Name, &tag.Description)
	if errors.Is(err, sql.ErrNoRows) {
		err = missingFor(auth)
	}
	return tag, err
}

func (s *Store) WriteConversationTag(ctx context.Context, auth model.Auth, r model.ConversationTagWrite) (model.ConversationTagAssignment, error) {
	var out model.ConversationTagAssignment
	if err := r.Validate(); err != nil {
		return out, err
	}
	err := s.txn(ctx, "conversation_tag."+r.Action, func(q querier) error {
		project, err := s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, r.ContextID, policy.MemoryWrite)
		if err != nil {
			return err
		}
		if err := s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, r.ConversationID); err != nil {
			return err
		}
		conv, err := loadConvRow(ctx, q, r.ConversationID)
		if errors.Is(err, model.ErrNotFound) || (err == nil && conv.Space != r.SpaceID) {
			return missingFor(auth)
		}
		if err != nil {
			return err
		}
		if conv.Deleted {
			return model.ErrDeleted
		}
		tag, err := findConversationTag(ctx, q, auth, r.SpaceID, project, r.TagID, "")
		if err != nil {
			return err
		}
		assigned := r.Action == "assign"
		query := "DELETE FROM conversation_tags WHERE space_id=? AND conversation_id=? AND tag_id=?"
		if assigned {
			if err := s.checkConversationTagBinding(ctx, q, auth, r.SpaceID, project, r.ConversationID); err != nil {
				return err
			}
			query = "INSERT OR IGNORE INTO conversation_tags(space_id,conversation_id,tag_id) VALUES(?,?,?)"
		}
		res, err := q.ExecContext(ctx, query, r.SpaceID, r.ConversationID, tag.ID)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed > 0 {
			target, err := json.Marshal([3]string{r.SessionID, r.ConversationID, tag.ID})
			if err != nil {
				return err
			}
			if err = audit(ctx, q, auth.Principal, "conversation_tag."+r.Action, string(target)); err != nil {
				return err
			}
		}
		out = model.ConversationTagAssignment{ConversationID: r.ConversationID, Tag: tag, Assigned: assigned}
		return nil
	})
	if err != nil {
		return model.ConversationTagAssignment{}, err
	}
	return out, nil
}

func (s *Store) checkConversationTagBinding(ctx context.Context, q querier, auth model.Auth, space, project, conversation string) error {
	rows, err := q.QueryContext(ctx, "SELECT m.event_id"+markFrom+
		"WHERE m.space_id=? AND coalesce(c.merged_into,c.id)=? AND m.conversation_id=? AND "+liveConversationMark,
		space, project, conversation)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var event string
		if err := rows.Scan(&event); err != nil {
			return err
		}
		denied, err := s.gateDenied(ctx, auth, space, event)
		if err != nil {
			return err
		}
		if !denied {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return model.ErrConversationTagNeedsBinding
}

func (s *Store) ListTaggedConversations(ctx context.Context, auth model.Auth, r model.TaggedConversationRequest) (model.TaggedConversationPage, error) {
	out := model.TaggedConversationPage{Conversations: []model.TaggedConversation{}}
	if err := r.Validate(); err != nil {
		return out, err
	}
	if r.Limit == 0 {
		r.Limit = 30
	}
	err := s.snapshot(ctx, func(q querier) error {
		if err := s.ready(); err != nil {
			return err
		}
		project, err := s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, r.ContextID, policy.MemoryHistory)
		if err != nil {
			return err
		}
		out.Tag, err = findConversationTag(ctx, q, auth, r.SpaceID, project, r.TagID, r.TagName)
		if err != nil {
			return err
		}
		rows, err := q.QueryContext(ctx, "SELECT v.id,v.title,v.provider,m.event_id"+markFrom+`
			JOIN conversation_tags tag ON tag.space_id=m.space_id AND tag.conversation_id=m.conversation_id
			JOIN conversations v ON v.id=tag.conversation_id AND v.space_id=tag.space_id AND v.deleted=0
			WHERE tag.space_id=? AND tag.tag_id=? AND tag.conversation_id>? AND coalesce(c.merged_into,c.id)=? AND `+liveConversationMark+
			" ORDER BY tag.conversation_id,m.event_id", r.SpaceID, out.Tag.ID, r.After, project)
		if err != nil {
			return err
		}
		defer rows.Close()
		last := ""
		for rows.Next() {
			var item model.TaggedConversation
			var event string
			if err := rows.Scan(&item.ConversationID, &item.Title, &item.Provider, &event); err != nil {
				return err
			}
			if item.ConversationID == last {
				continue
			}
			hidden, err := s.gateDenied(ctx, auth, r.SpaceID, event)
			if err != nil {
				return err
			}
			if hidden {
				continue
			}
			hidden, err = s.gateDenied(ctx, auth, r.SpaceID, item.ConversationID)
			if err != nil {
				return err
			}
			if hidden {
				continue
			}
			if len(out.Conversations) == r.Limit {
				out.NextAfter = last
				break
			}
			out.Conversations = append(out.Conversations, item)
			last = item.ConversationID
		}
		return rows.Err()
	})
	if err != nil {
		return model.TaggedConversationPage{}, err
	}
	return out, nil
}

// The assignment disappears with its last live project binding. This runs in
// the same transaction as removing or erasing that binding.
func pruneConversationTags(ctx context.Context, q querier, space, conversation string) error {
	_, err := q.ExecContext(ctx, `DELETE FROM conversation_tags AS tag WHERE tag.space_id=? AND tag.conversation_id=?
		AND NOT EXISTS (SELECT 1`+markFrom+`
		JOIN task_tags tt ON tt.id=tag.tag_id AND tt.space_id=tag.space_id AND tt.context_id=coalesce(c.merged_into,c.id)
		WHERE m.space_id=tag.space_id AND m.conversation_id=tag.conversation_id AND `+liveConversationMark+")", space, conversation)
	return err
}

func (s *ReadStore) ListTaggedConversations(ctx context.Context, auth model.Auth, r model.TaggedConversationRequest) (model.TaggedConversationPage, error) {
	return s.st.ListTaggedConversations(ctx, auth, r)
}
