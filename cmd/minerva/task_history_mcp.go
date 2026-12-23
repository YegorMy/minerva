package main

import (
	"context"

	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpConversationTaskHistory struct {
	model.ConversationTaskHistoryRequest
	// The MCP selector can supply the ID required by the owner request.
	ConversationID      *string `json:"conversation_id,omitempty"`
	CurrentConversation bool    `json:"current_conversation,omitempty"`
}

func addTaskHistoryTools(s *mcp.Server, space string, owner mcpOwner) {
	addMemoryTool(s, space, "conversation_task_history", "List task transitions for a conversation. Pass either its canonical conversation_id or current_conversation=true to use the host's --turn-file, including before the current conversation imports. Filter by relation=decided_here for decisions made in that conversation or relation=based_on for verified sources from it. Omit relation to include both. Set created_only to list task creations. Reads newest first, with limit default 30 (maximum 100). Pass the returned next_before as before for the next page.", owner.conversationTaskHistory)
	addAgentWriteTool(s, owner, space, "task_transition_source_correct", "Correct the evidence for an existing task transition without changing its status. Pass task_id, number, and expected_source_version from task_history. Supply source.kind=ref with the exact event_id and revision, plus request_id. Reuse the same request ID and arguments when retrying a write.", func(ctx context.Context, in model.TaskSourceCorrectionRequest) (any, error) {
		return owner.write(ctx, "task.source.correct", in.SessionID, in)
	})
}

func (o mcpOwner) conversationTaskHistory(ctx context.Context, in mcpConversationTaskHistory) (any, error) {
	id, err := o.resolveConversationID(in.SpaceID, in.ConversationID, in.CurrentConversation)
	if err != nil {
		return nil, err
	}
	p := in.ConversationTaskHistoryRequest
	p.ConversationID = id
	return o.call(ctx, "task.conversation_history", p)
}
