package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// cardReadParams adds the MCP view switch; the owner gets the CardLookup alone.
type cardReadParams struct {
	model.CardLookup
	Quotes bool `json:"quotes,omitempty"`
}

const cardReadHint = "Quote texts are omitted; every line, link and source of the full answer is listed. For this revision with every quote repeat the call with id=%s, revision=%d and quotes=true; without revision card_read returns the latest one. For one source call source_around with its span or ref. To change the card use card_write with action=edit."

func addCardTools(s *mcp.Server, space string, owner mcpOwner) {
	const description = "Save a person or event card. Send action=publish or draft, kind, title, aliases, sources and request_id. To change an existing card use action=edit. A publish or draft with id and expected_revision replaces the whole card and needs every source again, each span with its exact quote: read the card with quotes=true first. An edit takes id, expected_revision, request_id and only what changes: title, date, event_status, aliases_add, aliases_remove, sources, keep_sources and changes [{op:add|change|remove, list:lines|links, n, before, text, kind, target_id, keep_sources, sources}]; add takes text (a line) or kind and target_id (a link) with sources. n, before and keep_sources take the n numbers card_read returns for expected_revision; before is the line to land in front of, and without it add appends while change keeps the place. An unchanged line, link or card keeps its sources; a new line text, title, date or event_status stands only on what keep_sources and sources name. Each state line and link has its own sources. Use owner_turn with an exact quote, ref with an event revision (and span plus quote for an excerpt), or assistant_turn with a reason. A harness-started turn has no owner message. Events take date {from,to,precision:day|month|approx} and event_status planned|happened|cancelled. Links use kind participant, colleague, relative or context and target_id. First publication with a matching name returns conflict with candidates. Update one or explicitly list all candidates in distinct_from to publish a different person or event. Merge published cards with action=merge, id, expected_revision, target_id and target_expected_revision. Retire with action=retire, id and expected_revision."
	schema := writeInputSchema[model.CardWrite](space, owner.turnFile)
	// The rows of publish and draft share a type with card_read; n is only its output.
	delete(schema.Properties["lines"].Items.Properties, "n")
	delete(schema.Properties["links"].Items.Properties, "n")
	tool := &mcp.Tool{Name: "card_write", Description: description, InputSchema: schema, Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)}}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in model.CardWrite) (*mcp.CallToolResult, any, error) {
		out, err := owner.writeCard(ctx, in)
		return agentWriteResult(tool.Name, out, err)
	})
	addMemoryTool(s, space, "card_read", "Read one person or event card by id: the latest revision, or a historical one with revision. The result has the publication, aliases, state lines and links, each with its sources and the numbers n that card_write action=edit takes. Quote texts are omitted by default to keep the answer small; every line, link and source of the full answer is still listed. Pass quotes=true for the same card with every quote, keeping revision if you read a historical one, or open one source with source_around and its span or ref.", owner.readCard)
}

func (o mcpOwner) readCard(ctx context.Context, in cardReadParams) (any, error) {
	full, err := o.call(ctx, "card.read", in.CardLookup)
	if err != nil || in.Quotes {
		return full, err
	}
	raw, err := json.Marshal(full)
	if err != nil {
		return nil, err
	}
	short := struct {
		model.CardReadResult
		Hint string `json:"hint"`
	}{}
	if err := json.Unmarshal(raw, &short); err != nil {
		return nil, err
	}
	short.Hint = fmt.Sprintf(cardReadHint, short.Card.ID, short.Card.Revision)
	omitQuotes(short.Detail.Sources)
	for _, l := range short.Detail.Lines {
		omitQuotes(l.Sources)
	}
	for _, l := range short.Detail.Links {
		omitQuotes(l.Sources)
	}
	return short, nil
}

// omitQuotes drops the quoted text, the journal address and the ref a span repeats.
func omitQuotes(sources []model.CardEvidence) {
	for _, e := range sources {
		if s := e.TaskTransitionSource; s != nil {
			s.Quote, s.Journal = "", nil
			if s.Span != nil {
				s.Ref = nil
			}
		}
	}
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
