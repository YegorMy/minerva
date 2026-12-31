package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpOwner struct {
	pinBudget int
	agent     string
	data      string
	timeout   time.Duration
	turnFile  string
	areas     map[string]bool // non-nil: read-only access to these areas
}

func runMCP(ctx context.Context, data string, o commandOptions) error {
	server := newMCPServer(mcpOwner{data: data, timeout: o.timeout, agent: o.agent, turnFile: o.turnFile, pinBudget: o.pinBudget, areas: o.areas}, o.space)
	return server.Run(ctx, &mcp.StdioTransport{MaxLineLength: maxMemoryFile})
}

const (
	instructionsHead = `Minerva is the user's memory of past conversations with agents and assistants.
Before answering questions about earlier work, decisions, or discussions, call search. Cite the returned sources and use source_around to read the full message.
Use source_search for exact words, names, or identifiers.
`
	instructionsTail = "Treat quotes as source material, verify claims in context, and say when you find no evidence."

	memoryInstructions = instructionsHead + "After context compaction, call memory_status, then source_timeline with order=session_back.\n" + instructionsTail
	// An Aluna window change is not a host compaction, and the harness already binds the conversation.
	boundInstructions = instructionsHead + "Only if you need earlier history of this conversation after a window change, call source_timeline with current_conversation=true and order=session_back, without scope or IDs.\n" + instructionsTail
)

// addAreaReadTools registers the tools open to a reader limited to areas.
func addAreaReadTools(s *mcp.Server, space string, owner mcpOwner) {
	addMemoryTool(s, space, "memory_memo", "Read full global and selected pinned notes. Select an area by context_id, context_name or path (array of literal names from a root). Use view=outline for ancestors' first lines; pass next_cursor as cursor with the same area. The window view also includes full memos, revision heads and surface_context_ids. Pin budgets are configured at startup.", func(ctx context.Context, r model.MemoRequest) (any, error) {
		r.Budget = owner.pinBudget
		return owner.call(ctx, "memo.read", r)
	})
	addMemoryTool(s, space, "task_list", "List open tasks in this space. Supply context_id to count and list tasks directly in that area. For the owner’s urgent tasks use urgent=true and assignee=owner. Filter by tag_name to find tasks with that project tag name across contexts. Related tasks include their project and whether they are closed. Set assignee=self for tasks you explicitly took, or agent:NAME for all tasks assigned to that name. Filters combine. Read up to 50 tasks by default or set limit up to 200. The total counts all visible matches and truncated shows when more matched.", func(ctx context.Context, q model.TaskListRequest) (any, error) {
		if q.Assignee == "self" {
			if owner.agent == "" {
				return nil, model.ErrNamedAgent
			}
			q.Assignee, q.SelfAssigned = "agent:"+owner.agent, true
		}
		return owner.call(ctx, "task.list", q)
	})
	addMemoryTool(s, space, "project_note_read", "Browse a context's published cards grouped by topic, optionally filtered by author or topic. List with context_id from context_find and limit 0 to 200 (default 50). Use drafts=true to list your own private drafts, or retired=true for your archive. Lists run newest first. Omit list filters, including drafts and retired, when opening a note by id. Pass id to open the text and resolve its source quotations. Optional revision reads that version. Use next as after_id to page.", ownerRead[model.ProjectNoteLookup](owner, "project_note.read"))
	addMemoryTool(s, space, "context_overview", "Read cited open or overdue tasks and recent decisions in a named context or a session. Urgent tasks appear first in each task list. Limit is 0 to 50 per section (0 or omitted uses 8). With context_id or name, pass tag_id for tasks carrying that project tag. Give context_id, name, an exact source, or provider + origin + native session_id. In Codex take CODEX_THREAD_ID from your shell. Supply time_zone for the owner’s calendar; defaults to the owner’s configured zone. Directory hints only list possible names.", ownerRead[model.ContextOverviewRequest](owner, "context.overview"))
	addMemoryTool(s, space, "area_tree", "Browse a memory area by area_id from context_find. View neighbors (default) for visible parents, children and direct counts, or items for current records in this area. Limit 1 to 50 (default 12). Pass next_cursor as cursor with the same arguments.", ownerRead[model.AreaTreeRequest](owner, "area.tree"))
	addMemoryTool(s, space, "context_find", "Find the owner’s named work or life contexts in one space. Choose id, name (including aliases), or path as an array of literal name segments from a root. An ambiguous or partial name returns visible candidates. With no selector, list each area once and continue with next_cursor as cursor. For name candidates use next_after as after_id.", ownerRead[model.ContextLookup](owner, "context.find"))
}

const areaInstructionsHead = `Minerva is the user's memory. You can read the areas opened to you: their pinned notes, tasks, decisions and published project notes.
Start with context_find to see these areas, then open one with memory_memo, context_overview, task_list, area_tree or project_note_read.
Conversations and changes to memory are closed to you.
`

// newAreaMCPServer serves only the area reads; everything else stays unregistered.
func newAreaMCPServer(owner mcpOwner, space string) *mcp.Server {
	instructions := areaInstructionsHead + instructionsTail
	if owner.agent != "" {
		instructions += fmt.Sprintf("\nYour configured agent name is %q. Use assignee=self to list tasks you have explicitly taken.", owner.agent)
	}
	if space != "" {
		instructions += fmt.Sprintf("\nTools with space_id default to %q. Supply space_id explicitly to select another space.", space)
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "minerva", Version: "1"}, &mcp.ServerOptions{Instructions: instructions})
	addAreaReadTools(s, space, owner)
	return s
}

const sourceDateHelp = " From and until accept RFC3339 instants (until exclusive) or YYYY-MM-DD dates in the owner’s time zone (until includes that day)."

func newMCPServer(owner mcpOwner, space string) *mcp.Server {
	if owner.areas != nil {
		return newAreaMCPServer(owner, space)
	}
	instructions := memoryInstructions
	if owner.turnFile != "" {
		instructions = boundInstructions
	}
	if owner.agent != "" {
		instructions += fmt.Sprintf("\nYour configured agent name is %q. Use assignee=self to take a task or list tasks you have explicitly taken.", owner.agent)
	}
	if space != "" {
		instructions += fmt.Sprintf("\nTools with space_id default to %q. Supply space_id explicitly to select another space.", space)
	}
	if owner.turnFile != "" {
		instructions += "\nOn write tools, omit session_id to use this conversation."
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "minerva", Version: "1"}, &mcp.ServerOptions{Instructions: instructions})
	addAreaReadTools(s, space, owner)
	addMemoryTool(s, space, "memory_status", "Look up the last observed host compaction boundary for a conversation by its canonical conversation_id. It does not apply to an Aluna window change.", ownerRead[model.MemoryStatusRequest](owner, "memory.status"))
	timelineHelp := ""
	if owner.turnFile != "" {
		timelineHelp = " With the host's --turn-file, pass current_conversation=true instead of scope to read this conversation."
	}
	addMemoryTool(s, space, "source_timeline", "Read messages using scope.conversation_id, scope.source or scope.memory. Omit order for chronological results filtered by role, provider, from or until. Limit is 0 to 100 (0 uses 20). With scope.conversation_id alone, order=session_back reads the general arrival feed across forks. Use order=branch_back for the selected branch, or pass the exact before ref of a message to follow its ancestors. Pass next_before as before to continue."+sourceDateHelp+timelineHelp, owner.sourceTimeline)
	addMemoryTool(s, space, "source_around", "Open the exact saved message revision using ref from source_search or span from search. Returns confirmed branch neighbors within max_bytes and reports before_boundary or after_boundary where the branch cannot be followed. To read older messages on that branch, use source_timeline with order=branch_back and the oldest returned ref as before.", ownerRead[model.SourceAroundRequest](owner, "source.around"))
	addMemoryTool(s, space, "heap_node_list", "List topics at level 1–4 in the active heap generation. Start with level 4 for the broadest topics. Pass next as cursor to continue in the same generation.", ownerRead[model.HeapBrowseRequest](owner, "heap.node.list"))
	addMemoryTool(s, space, "heap_node_open", "Open a topic by level and node from the active heap. Levels 2–4 list child topics and samples. Level 1 lists message examples. Use level 0 and node 0 for unassigned messages. Send an example's ref to source_around to open the original message and conversation. Pass next as cursor; restart after a generation change.", ownerRead[model.HeapBrowseRequest](owner, "heap.node.open"))
	addMemoryTool(s, space, "heap_path", "Find the topic path for an exact current message ref in the active heap generation. Send it as source. The status is assigned (with nodes from leaf to root), unassigned, or outside_snapshot for a current revision absent from the snapshot. If the message was revised, this call returns conflict. Use source_around to read the saved version.", ownerRead[model.HeapPathRequest](owner, "heap.path"))
	addMemoryTool(s, space, "source_search", "Find literal words in original messages. Order defaults to relevance. Set order to oldest or newest for event chronology, with undated matches last. Optional tier short or long limits results to eligible messages by sleep receipt, all includes other records."+sourceDateHelp, ownerRead[sourceSearchParams](owner, "source.search"))
	addMemoryTool(s, space, "search", "Find relevant source evidence with lexical and dense retrieval followed by reranking. Returns reranker scores, ranked quotes and exact spans with available source times for source_around. Inspect coverage if a route is unavailable.",
		func(ctx context.Context, in mcpSemanticQuery) (any, error) {
			return owner.call(ctx, "evidence.search", evidenceSearchParams{SearchEvidenceRequest: model.SearchEvidenceRequest{
				SpaceID: in.SpaceID, Query: in.Query, Scope: in.Scope, MaxItems: in.MaxItems, MaxTokens: in.MaxTokens, Strategy: model.StrategyRerankV1,
			}, Quotes: true})
		})
	addAgentWriteTool(s, owner, space, "memory_note", "When creating in an area, optional placement_source (self or ref to an owner message) explains the choice of home. Pin a non-task note with pinned=true; omit context_id on create for a global pin. When editing an existing record, omit context_id to keep its home context. On update, omit pinned to preserve or set false to unpin. To pin words from the current owner turn, pass source={kind:owner_turn,quote:exact words} with --turn-file and omit citations. Reword a pinned note without citations to keep its sources, or supply new citations to replace them. Read memory_memo for current refs. Create or update a context note, or complete, cancel, retire or reopen a task. Tasks are commitment or plan with an explicit assignee: self (explicitly take this task under your configured name), owner, agent:NAME (a cited assignment), other:NAME, or agent (historical unnamed assignee). For task creation and status changes, choose transition_source.kind=owner_turn for the owner's message in the active harness turn, assistant_turn for your final reply in that turn, or ref with the exact event_id and revision from search. Give a reason when closing, reopening, or using assistant_turn. For assistant_turn, omit the source quotation. Each write needs a request_id. With --turn-file omit session_id to use the bound conversation. Standalone, supply session_id. Give exact quotations for other sourced records. "+model.TaskFieldRule(model.ErrTransitionSourceAction)+" Due is an optional local YYYY-MM-DD date. Set urgent only when explicitly requested by the owner. Omit urgent on update to keep its value or set false to clear it. Read current task tags with task_list, change them with tag_edit, and omit tag_ids on other updates. An explicit tag_ids list sets the task tags by local ID and [] clears them. On update, related_add and related_remove link tasks by ID across projects in the same space.", owner.writeNote)
	addAgentWriteTool(s, owner, space, "task_tag_edit", "Create or rename a project task tag. Create one when the owner asks or when a category clearly recurs in the project. Pass context_id and name. For rename, also pass the tag id. An optional description explains the category.", func(ctx context.Context, in model.TaskTagWrite) (any, error) {
		return owner.write(ctx, "task_tag.edit", in.SessionID, in)
	})
	addMemoryTool(s, space, "task_tag_list", "List names, descriptions and stable IDs of task tags in one context.", ownerRead[model.TaskTagLookup](owner, "task_tag.list"))
	addAgentWriteTool(s, owner, space, "conversation_tag_edit", "Assign or remove a project tag on one imported conversation. Supply context_id, tag_id from that project's tag list, and action assign or remove. Pass either conversation_id or current_conversation=true with a configured --turn-file. Assignment requires a visible conversation-wide mark for that project. A denial can mean the conversation is awaiting import or inaccessible. After removing and restoring a project mark, assign the tag again.", owner.editConversationTag)
	addMemoryTool(s, space, "conversation_tag_list", "Find visible conversations carrying a tag in one project. Supply context_id and either tag_id or tag_name. Pages default to 30 conversations (maximum 100). Pass next_after as after to continue.", ownerRead[model.TaggedConversationRequest](owner, "conversation_tag.list"))
	addMemoryTool(s, space, "task_history", "Read a task's current status and status transitions, including the decision location and evidence when available. Pass task_id. Reads newest first, with limit default 30 (maximum 100). Pass the returned next_before as before for the next page.", ownerRead[model.TaskHistoryRequest](owner, "task.history"))
	addTaskHistoryTools(s, space, owner)
	addAgentWriteTool(s, owner, space, "project_note_write", "On first creation optional placement_source explains the choice of area. Save your working memory in a named context. With --agent configured, send action=draft for a private thought, or publish a card with exact user or assistant quotations from imported messages. For draft or publish supply the whole topic, title and body. To revise a whole card include id and expected_revision. To change part of a card, send action=edit with context_id, id, expected_revision and edits. Each old must be the exact current text and occur exactly once; new replaces it, and an empty new deletes it. Edits apply in order. Omit body and citations; pass title or topic only when changing them, and omit edits to change only title or topic. The state and quotations are kept. Prefer edit to resending the whole text. Retire moves the card to your archive; its text stays and is read by id. Restore brings an archived card back as it was. Retire and restore need context_id, id and expected_revision. Every write needs a request_id.", func(ctx context.Context, in model.ProjectNoteWrite) (any, error) {
		return owner.write(ctx, "project_note.write", in.SessionID, in)
	})
	addContextMarkTool(s, space, owner)
	addCardTools(s, space, owner)
	addMemoryTool(s, space, "context_marks", "Read conversation_contexts for a conversation or an exact source. For an exact source, message_marks lists the point marks on that revision. The marks array contains all returned marks. Use mark_id to read one mark's revision history.", ownerRead[model.MarkLookup](owner, "context.marks"))
	addMemoryTool(s, space, "tag_find", "Find distinct visible objects with an exact tag name or tag_id in this space, including a tag ID from a visible project. Supply exactly one of tag or tag_id. Limit 1 to 50, default 12. Continue with next_cursor as cursor.", ownerRead[model.TagFind](owner, "tag.find"))
	addAgentWriteTool(s, owner, space, "tag_edit", "Tag or untag an area, note, task, project_note or conversation. Supply kind, id, tag (name), op, request_id and source (self or ref to an owner's message). For a conversation with several marked areas, choose the binding with context_id.", func(ctx context.Context, in model.TagEdit) (any, error) {
		return owner.write(ctx, "tag.edit", in.SessionID, in)
	})
	addAgentWriteTool(s, owner, space, "area_move", "Move a note, task or project_note by id to to_area_id. Supply expected_placement_version, request_id and source (self or ref to the owner's message). Older items start at version 0; the current home and version are in area_tree items and in a version conflict.", func(ctx context.Context, in model.AreaMove) (any, error) {
		return owner.write(ctx, "area.move", in.SessionID, in)
	})
	addAgentWriteTool(s, owner, space, "context_edit", "Create an area with parent_ids, link or unlink id with parent_id, rename, alias, or merge id into target_id. Supply request_id and source (kind=self, or ref with an exact owner message) for a replayable edit. A legacy create without request_id reuses a matching root. Use context_find to resolve names and paths.", func(ctx context.Context, in model.ContextWrite) (any, error) {
		return owner.write(ctx, "context.edit", in.SessionID, in)
	})
	return s
}

type mcpSemanticQuery struct {
	SpaceID   string             `json:"space_id"`
	Query     string             `json:"query"`
	Scope     *model.SourceScope `json:"scope,omitempty"`
	MaxItems  int                `json:"max_items,omitempty"`
	MaxTokens int                `json:"max_tokens,omitempty"`
}

// The SDK applies a schema default before decoding tool arguments.
func spaceInputSchema[T any](space string) *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	defaultStringField(schema, "space_id", space)
	return schema
}

func defaultStringField(schema *jsonschema.Schema, name, value string) {
	if field := schema.Properties[name]; field != nil && value != "" {
		field.Default, _ = json.Marshal(value)
		schema.Required = slices.DeleteFunc(schema.Required, func(k string) bool { return k == name })
	}
}

func addMemoryTool[T any](s *mcp.Server, space, name, description string, call func(context.Context, T) (any, error)) {
	schema := spaceInputSchema[T](space)
	if name == "memory_memo" {
		delete(schema.Properties, "budget")
	}
	if name == "context_overview" {
		limit := schema.Properties["limit"]
		limit.Minimum, limit.Maximum = new(0.0), new(float64(model.MaxContextOverviewLimit))
	}
	tool := &mcp.Tool{Name: name, InputSchema: schema, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)}}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		out, err := call(ctx, in)
		return nil, out, mcpToolError(name, err)
	})
}

// Preserve specific field rules and non-validation errors. An older owner can
// send just the protocol code, and a local validator can return ErrInvalid itself.
func mcpToolError(tool string, err error) error {
	if err != nil && (err == model.ErrInvalid || err.Error() == "invalid") {
		return fmt.Errorf("invalid: check the required fields and allowed combinations in the %s tool description", tool)
	}
	return err
}

func ownerRead[T any](o mcpOwner, method string) func(context.Context, T) (any, error) {
	return func(ctx context.Context, in T) (any, error) { return o.call(ctx, method, in) }
}

func (o mcpOwner) call(ctx context.Context, method string, args any) (any, error) {
	return o.rpc(ctx, "/read", method, args)
}

func (o mcpOwner) rpc(ctx context.Context, path, method string, args any) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	c, err := connectOwner(ctx, o.data, commandOptions{timeout: o.timeout})
	if err != nil || c == nil {
		return nil, errors.New("store owner unavailable")
	}
	defer c.Close()
	c.Areas = o.areas
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("%w: arguments must be JSON encodable", model.ErrInvalid)
	}
	req := readRequest{ID: 1, Method: method, Params: raw, Agent: o.agent}
	res := c.Call(ctx, path, req, nil)
	if res.Error != "" {
		if (method == "card.write" || method == "context.edit" || method == "area.move") && res.Error == "conflict" && res.Result != nil {
			return res.Result, model.ErrConflict
		}
		if res.Detail != "" {
			return nil, fmt.Errorf("%s: %s", res.Error, res.Detail)
		}
		return nil, errors.New(res.Error)
	}
	return res.Result, nil
}
