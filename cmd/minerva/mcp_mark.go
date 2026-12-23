package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/model"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func addContextMarkTool(s *mcp.Server, space string, owner mcpOwner) {
	schema := writeInputSchema[model.MarkWrite](space, owner.turnFile)
	schema.Properties["action"].Enum = []any{"attach", "remove"}
	shape, err := schema.Resolve(nil)
	if err != nil {
		panic(err)
	}
	tool := &mcp.Tool{
		Name: "context_mark", InputSchema: schema, Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)},
		Description: "Attach requires context_id and a reference to an exact message: evidence.event_id and evidence.revision. Get the reference from source_search. When own_conversation_id matches the cited message's conversation, the default scope expands from that message to the conversation. To remove a mark, pass mark_id and expected_revision.",
	}
	// The SDK's default enum error includes the rejected value. Only expose field rules.
	s.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result := new(mcp.CallToolResult)
		mark, err := owner.decodeMarkArgs(req.Params.Arguments, space, shape)
		if err != nil {
			result.SetError(mcpToolError(tool.Name, err))
			return result, nil
		}
		out, err := owner.rpc(ctx, "/write", "context.mark", mark)
		if err != nil {
			result.SetError(mcpToolError(tool.Name, err))
			return result, nil
		}
		text, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		result.Content = []mcp.Content{&mcp.TextContent{Text: string(text)}}
		result.StructuredContent = out
		return result, nil
	})
}

func (o mcpOwner) decodeMarkArgs(raw json.RawMessage, space string, shape *jsonschema.Resolved) (model.MarkWrite, error) {
	session, _ := turnFileSession(o.turnFile)
	mark := model.MarkWrite{SpaceID: space, SessionID: session}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return mark, errors.New("invalid: context_mark arguments must be an object")
	}
	schemaErr := shape.Validate(args)
	if err := json.Unmarshal(raw, &mark); err != nil {
		var field *json.UnmarshalTypeError
		if errors.As(err, &field) && field.Field != "" {
			return mark, fmt.Errorf("invalid: %s must have its declared type (%s)", field.Field, field.Type)
		}
		return mark, errors.New("invalid: context_mark arguments must match the published schema")
	}
	if err := o.checkWriteSession(mark.SessionID); err != nil {
		return mark, err
	}
	if err := mark.Validate(); err != nil {
		return mark, err
	}
	if schemaErr != nil {
		return mark, errors.New("invalid: use the field names and types declared by context_mark")
	}
	return mark, nil
}
