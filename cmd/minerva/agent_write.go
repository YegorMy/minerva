package main

import (
	"bytes"
	"context"

	"aluna/minerva"
	"aluna/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only the owner's write socket path dispatches mutations. The read-only
// JSON-lines transport and /read do not accept these methods.
func dispatchAgentWrite(ctx context.Context, svc *minerva.Service, req readRequest) readResponse {
	var result any
	var err error
	switch req.Method {
	case "task_tag.edit":
		var p model.TaskTagWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := model.Auth{Principal: "agent/" + p.SessionID, Spaces: []string{p.SpaceID}, Writable: true}
			result, err = svc.WriteTaskTag(ctx, auth, p)
		}
	case "context.edit":
		var p model.ContextWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := model.Auth{Principal: "local-owner", Owner: true}
			if p.SessionID != "" {
				auth = model.Auth{Principal: "agent/" + p.SessionID, Spaces: []string{p.SpaceID}, Writable: true}
			}
			result, err = svc.WriteOwnerContext(ctx, auth, p)
		}
	case "memory.note":
		var p model.AgentNoteWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := model.Auth{Principal: "agent/" + p.SessionID, Spaces: []string{p.SpaceID}, Writable: true}
			result, err = svc.WriteAgentNote(ctx, auth, p)
		}
	case "context.mark":
		var p model.MarkWrite
		if err = decodeReadRequest(bytes.NewReader(req.Params), &p); err == nil {
			auth := model.Auth{Principal: "agent/" + p.SessionID, Spaces: []string{p.SpaceID}, Writable: true}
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

func addAgentWriteTool[T any](s *mcp.Server, space string, owner mcpOwner, name, description, method string) {
	tool := &mcp.Tool{Name: name, InputSchema: spaceInputSchema[T](space), Description: description, Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)}}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		out, err := owner.rpc(ctx, "/write", method, in)
		return nil, out, err
	})
}
