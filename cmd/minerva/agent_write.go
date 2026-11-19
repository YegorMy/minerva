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
	if req.Method != "context.edit" {
		return readResponse{ID: req.ID, Error: "invalid"}
	}
	var p model.ContextWrite
	if decodeReadRequest(bytes.NewReader(req.Params), &p) != nil {
		return readResponse{ID: req.ID, Error: "invalid"}
	}
	result, err := svc.WriteOwnerContext(ctx, model.Auth{Principal: "local-owner", Owner: true}, p)
	if err != nil {
		return readResponse{ID: req.ID, Error: readErrorCode(err)}
	}
	return readResponse{ID: req.ID, Result: result}
}

func addAgentWriteTool[T any](s *mcp.Server, owner mcpOwner, name, description, method string) {
	tool := &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)}}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		out, err := owner.rpc(ctx, "/write", method, in)
		return nil, out, err
	})
}
