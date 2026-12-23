package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The local MCP process adds the decision address after decoding tool arguments.
type memoryNoteParams struct {
	model.AgentNoteWrite
	PinBudget    int                         `json:"pin_budget,omitempty"`
	Decision     *model.TaskDecisionLocation `json:"decision,omitempty"`
	OwnerEventID string                      `json:"owner_event_id,omitempty"`
}

// Only the owner's write socket path dispatches mutations. The read-only
// JSON-lines transport and /read do not accept these methods.
func dispatchAgentWrite(ctx context.Context, svc *minerva.Service, req readRequest, o commandOptions) readResponse {
	if req.Areas != nil {
		return readResponse{ID: req.ID, Error: readErrorCode(model.ErrDenied)}
	}
	if req.Agent != "" && !model.ValidAgentName(req.Agent) {
		return readResponse{ID: req.ID, Error: readErrorCode(model.ErrInvalid)}
	}
	writer := func(session, space string) model.Auth {
		principal := "agent/" + session
		if req.Agent != "" {
			principal = "agent:" + req.Agent
		}
		return model.Auth{Principal: principal, Spaces: []string{space}, Writable: true}
	}
	var result any
	var err error
	switch req.Method {
	case "card.write", "card.replay":
		var p model.CardMutation
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			p.ReplayOnly = req.Method == "card.replay"
			var receipt model.CardReceipt
			receipt, err = svc.WriteCard(ctx, writer(p.SessionID, p.SpaceID), p)
			if receipt.Operation != "" {
				result = receipt
			}
			var dup *model.CardDuplicates
			if errors.As(err, &dup) {
				return readResponse{ID: req.ID, Error: "conflict", Result: map[string]any{"error": "conflict", "candidates": dup.Candidates}}
			}
		}
	case "project_note.write":
		var p model.ProjectNoteWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			result, err = svc.WriteProjectNote(ctx, writer(p.SessionID, p.SpaceID), p)
		}
	case "task_tag.edit":
		var p model.TaskTagWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := writer(p.SessionID, p.SpaceID)
			result, err = svc.WriteTaskTag(ctx, auth, p)
		}
	case "conversation_tag.edit":
		var p model.ConversationTagWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			result, err = svc.WriteConversationTag(ctx, writer(p.SessionID, p.SpaceID), p)
		}
	case "task.source.correct":
		var p model.TaskSourceCorrectionRequest
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			result, err = svc.CorrectTaskTransitionSource(ctx, writer(p.SessionID, p.SpaceID), p)
		}
	case "tag.edit":
		var p model.TagEdit
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			if p.SessionID == "" && req.Agent == "" {
				err = model.InvalidField("supply session_id or use a named agent")
				break
			}
			result, err = svc.EditTag(ctx, writer(p.SessionID, p.SpaceID), p)
		}
	case "area.move":
		var p model.AreaMove
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			if p.SessionID == "" && req.Agent == "" {
				err = model.InvalidField("supply session_id or use a named agent")
				break
			}
			result, err = svc.MoveAreaItem(ctx, writer(p.SessionID, p.SpaceID), p)
			var clash *model.PlacementConflict
			if errors.As(err, &clash) {
				return readResponse{ID: req.ID, Error: "conflict", Detail: clash.Error(), Result: map[string]any{"error": "conflict", "current_area_id": clash.AreaID, "placement_version": clash.Version}}
			}
		}
	case "context.edit":
		var p model.ContextWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := model.Auth{Principal: "local-owner", Owner: true}
			if p.SessionID != "" || req.Agent != "" {
				auth = writer(p.SessionID, p.SpaceID)
			}
			result, err = svc.WriteOwnerContext(ctx, auth, p)
			var clash *model.AreaNameConflict
			if errors.As(err, &clash) {
				return readResponse{ID: req.ID, Error: "conflict", Result: map[string]any{"error": "conflict", "detail": clash.Error(), "candidates": []*model.OwnerContext{clash.Candidate}}}
			}
		}
	case "memory.note", "memory.note.replay":
		var p memoryNoteParams
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := writer(p.SessionID, p.SpaceID)
			p.AgentNoteWrite.PinBudget = p.PinBudget
			if req.Method == "memory.note.replay" {
				result, err = svc.ReplayAgentNote(ctx, auth, p.AgentNoteWrite)
			} else {
				p.AgentNoteWrite.Decision, p.AgentNoteWrite.OwnerEventID = p.Decision, p.OwnerEventID
				result, err = writeOwnerNote(ctx, svc, auth, p.AgentNoteWrite, o)
			}
		}
	case "context.mark":
		var p model.MarkWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := writer(p.SessionID, p.SpaceID)
			result, err = svc.WriteOwnerMark(ctx, auth, p)
		}
	default:
		err = model.ErrInvalid
	}
	if err != nil {
		return readResponse{ID: req.ID, Error: readErrorCode(err), Detail: model.TaskFieldRule(err)}
	}
	return readResponse{ID: req.ID, Result: result}
}

func writeInputSchema[T any](space, turnFile string) *jsonschema.Schema {
	schema := spaceInputSchema[T](space)
	if session, err := turnFileSession(turnFile); err == nil {
		defaultStringField(schema, "session_id", session)
		schema.Properties["session_id"].Description = "Omit to use the bound conversation. An explicit session_id must match it."
	}
	return schema
}

func addAgentWriteTool[T any](s *mcp.Server, owner mcpOwner, space, name, description string, call func(context.Context, T) (any, error)) {
	tool := &mcp.Tool{Name: name, InputSchema: writeInputSchema[T](space, owner.turnFile), Description: description, Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)}}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		out, err := call(ctx, in)
		return agentWriteResult(name, out, err)
	})
}

func (o mcpOwner) write(ctx context.Context, method, session string, args any) (any, error) {
	if err := o.checkWriteSession(session); err != nil {
		return nil, err
	}
	return o.rpc(ctx, "/write", method, args)
}

func agentWriteResult(name string, out any, err error) (*mcp.CallToolResult, any, error) {
	if err != nil && out != nil {
		raw, e := json.Marshal(out)
		if e != nil {
			return nil, nil, e
		}
		return &mcp.CallToolResult{IsError: true, StructuredContent: out, Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
	}
	return nil, out, mcpToolError(name, err)
}
