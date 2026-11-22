package main

import (
	"context"
	"fmt"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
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
	addAgentWriteTool(s, space, "task_transition_source_correct", "Correct the evidence for an existing task transition without changing its status. Pass task_id, number, and expected_source_version from task_history. Supply source.kind=ref with the exact event_id and revision, plus session_id and request_id. Reuse the same request ID and arguments when retrying a write.", ownerWrite[model.TaskSourceCorrectionRequest](owner, "task.source.correct"))
}

func (o mcpOwner) conversationTaskHistory(ctx context.Context, in mcpConversationTaskHistory) (any, error) {
	p := in.ConversationTaskHistoryRequest
	switch {
	case in.ConversationID != nil && !in.CurrentConversation:
		p.ConversationID = *in.ConversationID
	case in.ConversationID == nil && in.CurrentConversation:
		turn, err := readAlunaTurn(o.turnFile, p.SpaceID)
		if err == model.ErrTaskTurnUnavailable {
			return nil, fmt.Errorf("%w\nThe current conversation requires an available host turn file.", err)
		}
		if err != nil {
			return nil, err
		}
		key := turn.conversationKey()
		p.ConversationID = app.ConversationID(key.SpaceID, key.Provider, key.Origin, key.ExternalID)
	default:
		return nil, fmt.Errorf("%w: choose either conversation_id or current_conversation=true", model.ErrInvalid)
	}
	return o.call(ctx, "task.conversation_history", p)
}
