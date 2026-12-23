package main

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

type mcpConversationTagEdit struct {
	model.ConversationTagWrite
	// The MCP selector can supply the ID required by the owner request.
	ConversationID      *string `json:"conversation_id,omitempty"`
	CurrentConversation bool    `json:"current_conversation,omitempty"`
}

func (o mcpOwner) editConversationTag(ctx context.Context, in mcpConversationTagEdit) (any, error) {
	if err := o.checkWriteSession(in.SessionID); err != nil {
		return nil, err
	}
	id, err := o.resolveConversationID(in.SpaceID, in.ConversationID, in.CurrentConversation)
	if err != nil {
		return nil, err
	}
	p := in.ConversationTagWrite
	p.ConversationID = id
	return o.rpc(ctx, "/write", "conversation_tag.edit", p)
}
