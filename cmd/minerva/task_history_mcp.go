package main

import (
	"aluna/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addTaskHistoryTools(s *mcp.Server, space string, owner mcpOwner) {
	addMemoryTool(s, space, "conversation_task_history", "List task transitions linked to a canonical conversation_id. Filter by relation=decided_here for decisions made in that conversation or relation=based_on for verified sources from it. Omit relation to include both. Set created_only to list task creations. Reads newest first, with limit default 30 (maximum 100). Pass the returned next_before as before for the next page.", ownerRead[model.ConversationTaskHistoryRequest](owner, "task.conversation_history"))
	addAgentWriteTool(s, space, "task_transition_source_correct", "Correct the evidence for an existing task transition without changing its status. Pass task_id, number, and expected_source_version from task_history. Supply source.kind=ref with the exact event_id and revision, plus session_id and request_id. Reuse the same request ID and arguments when retrying a write.", ownerWrite[model.TaskSourceCorrectionRequest](owner, "task.source.correct"))
}
