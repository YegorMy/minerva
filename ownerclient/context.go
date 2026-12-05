package ownerclient

import (
	"context"

	"aluna/minerva/model"
)

// AreaTree browses direct neighbors or items in one home.
func (c *Client) AreaTree(ctx context.Context, req model.AreaTreeRequest) (model.AreaTreeResult, error) {
	return call[model.AreaTreeResult](ctx, c, "/read", "area.tree", req)
}

// FindOwnerContexts lists or resolves named contexts visible in the requested space.
func (c *Client) FindOwnerContexts(ctx context.Context, req model.ContextLookup) (model.ContextMatches, error) {
	return call[model.ContextMatches](ctx, c, "/read", "context.find", req)
}

// ContextOverview reads the context by name, ID or imported session. The request
// may override the owner's calendar by supplying an IANA time zone.
func (c *Client) ContextOverview(ctx context.Context, req model.ContextOverviewRequest) (model.ContextOverview, error) {
	return call[model.ContextOverview](ctx, c, "/read", "context.overview", req)
}

// WriteOwnerMark links a conversation to a context using an imported source
// revision. The owner records agent/<SessionID> as the author.
func (c *Client) WriteOwnerMark(ctx context.Context, req model.MarkWrite) (model.OwnerMark, error) {
	if req.Action == "attach" {
		if req.Scope != "" && req.Scope != "conversation" {
			return model.OwnerMark{}, model.ErrInvalid
		}
		req.Scope = "conversation"
	}
	return call[model.OwnerMark](ctx, c, "/write", "context.mark", req)
}

// LookupJournalEvent resolves the harness's native identifiers to a source revision after import.
func (c *Client) LookupJournalEvent(ctx context.Context, space, origin, sessionID, eventID string) (model.SourceRef, error) {
	return call[model.SourceRef](ctx, c, "/read", "aluna.event", model.JournalEventLookup{SpaceID: space, Origin: origin, SessionID: sessionID, EventID: eventID})
}

// ListTasks reads visible open tasks across a space, with a total count before the limit.
func (c *Client) ListTasks(ctx context.Context, r model.TaskListRequest) (model.TaskList, error) {
	return call[model.TaskList](ctx, c, "/read", "task.list", r)
}
