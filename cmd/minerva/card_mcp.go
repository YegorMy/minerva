package main

import (
	"context"
	"encoding/json"

	"aluna/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addCardTools(s *mcp.Server, space string, owner mcpOwner) {
	const description = "Save a person or event card. Send action=publish or draft, kind, title, aliases, sources and request_id. Send a full snapshot with id and expected_revision to update. Each state line and link has its own sources. Use owner_turn with an exact quote, ref with an event revision (and span plus quote for an excerpt), or assistant_turn with a reason. A harness-started turn has no owner message. Events take date {from,to,precision:day|month|approx} and event_status planned|happened|cancelled. Links use kind participant, colleague, relative or context and target_id. First publication with a matching name returns conflict with candidates. Update one or explicitly list all candidates in distinct_from to publish a different person or event. Merge published cards with action=merge, id, expected_revision, target_id and target_expected_revision. Retire with action=retire, id and expected_revision."
	tool := &mcp.Tool{Name: "card_write", Description: description, InputSchema: writeInputSchema[model.CardWrite](space, owner.turnFile), Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)}}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in model.CardWrite) (*mcp.CallToolResult, any, error) {
		out, err := owner.writeCard(ctx, in)
		if err != nil && out != nil {
			raw, e := json.Marshal(out)
			if e != nil {
				return nil, nil, e
			}
			return &mcp.CallToolResult{IsError: true, StructuredContent: out, Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
		}
		return nil, out, mcpToolError(tool.Name, err)
	})
	addMemoryTool(s, space, "card_read", "Read one person or event card by id. An optional revision opens that historical version. The result includes publication, aliases, cited state lines and links.", ownerRead[model.CardLookup](owner, "card.read"))
}

func (o mcpOwner) writeCard(ctx context.Context, in model.CardWrite) (any, error) {
	p := model.CardMutation{CardWrite: in}
	if receipt, err := o.checkSessionOrReplay(ctx, in.SessionID, "card.replay", p); err != nil || receipt != nil {
		return receipt, err
	}
	if o.turnFile != "" {
		t, err := readAlunaTurn(o.turnFile, in.SpaceID)
		if err != nil {
			// A committed retry still has its receipt after the turn file disappears.
			prior, e := o.rpc(ctx, "/write", "card.replay", p)
			if prior != nil || e != nil {
				return prior, e
			}
			return nil, err
		}
		p.Decision = &model.TaskDecisionLocation{Conversation: t.conversationKey(), TurnID: t.TurnID}
		p.OwnerEventID = t.OwnerEventID
	}
	return o.rpc(ctx, "/write", "card.write", p)
}
