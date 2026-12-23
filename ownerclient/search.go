// Package ownerclient queries the running Minerva owner over its local Unix socket.
package ownerclient

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
)

// ErrUnavailable means there is no running owner for the selected store.
var ErrUnavailable = ownersocket.ErrUnavailable

type Client struct {
	socket      *ownersocket.Client
	readerAgent string
}

// Open connects to the existing owner and never opens or creates a database.
// Supply a context deadline for both connection and individual searches.
func Open(ctx context.Context, data string) (*Client, error) {
	return OpenForAgent(ctx, data, "")
}

// OpenForAgent uses the same named reader as MCP, so the window can hand a cursor to its agent.
func OpenForAgent(ctx context.Context, data, agent string) (*Client, error) {
	return OpenForAreas(ctx, data, agent, nil)
}

// OpenForAreas limits the client to the given areas (see model.Auth.Areas); nil means no limit.
func OpenForAreas(ctx context.Context, data, agent string, areas map[string]bool) (*Client, error) {
	if agent != "" && !model.ValidAgentName(agent) {
		return nil, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := ownersocket.Locate(data)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, ErrUnavailable
	}
	c, err := ownersocket.Connect(ctx, path, nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if c == nil {
		return nil, ErrUnavailable
	}
	c.Areas = areas
	return &Client{socket: c, readerAgent: agent}, nil
}
func (c *Client) Close() { c.socket.Close() }

// WithRecallID correlates one evidence search with its owner log entry. Pass
// 16 random bytes encoded as 32 lowercase hex characters.
func WithRecallID(ctx context.Context, id string) context.Context {
	return ownersocket.WithRecallID(ctx, id)
}

// SearchEvidence always requests reranking and exact quotes with their source spans.
// MaxItems, MaxTokens and Scope use the standard Minerva search semantics.
func (c *Client) SearchEvidence(ctx context.Context, req model.SearchEvidenceRequest) (SearchResult, error) {
	req.Strategy = model.StrategyRerankV1
	return call[SearchResult](ctx, c, "/read", "evidence.search", struct {
		model.SearchEvidenceRequest
		Quotes bool `json:"quotes"`
	}{req, true})
}

// SourceAround reads the message of a span, or of a source revision, with its
// neighbours on the branch: the standard source_around of Minerva.
func (c *Client) SourceAround(ctx context.Context, req model.SourceAroundRequest) (model.SourcePage, error) {
	return call[model.SourcePage](ctx, c, "/read", "source.around", req)
}

func call[T any](ctx context.Context, c *Client, path, method string, params any) (T, error) {
	var zero T
	raw, err := json.Marshal(params)
	if err != nil {
		return zero, err
	}
	var result *T
	req := ownersocket.Request{ID: 1, Method: method, Params: raw}
	if path == "/read" || method == "tag.edit" {
		req.Agent = c.readerAgent
	}
	out := c.socket.Call(ctx, path, req, &result)
	if out.Error != "" {
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, ownersocket.ErrorForCode(out.Error)
	}
	if result == nil {
		return zero, errors.New("missing owner result")
	}
	return *result, nil
}

type SearchResult struct {
	Status   string   `json:"status"`
	Coverage Coverage `json:"coverage"`
	Hits     []Hit    `json:"hits"`
}

type Coverage struct {
	Rerank           *model.RerankCoverage `json:"rerank,omitempty"`
	SearchProfileID  string                `json:"search_profile_id,omitempty"`
	Strategy         model.SearchStrategy  `json:"strategy"`
	Routes           []Route               `json:"routes"`
	Truncated        bool                  `json:"truncated"`
	TruncationReason string                `json:"truncation_reason,omitempty"`
}

type Route struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type Hit struct {
	Score  *float64 `json:"score,omitempty"` // Raw reranker score when supplied by the owner.
	Rank   int      `json:"rank"`
	Routes []string `json:"routes"`
	Spans  []Span   `json:"spans"`
}

type Span struct {
	model.SpanRef
	OccurredAt *time.Time        `json:"occurred_at,omitempty"`
	SourceTime *model.SourceTime `json:"source_time,omitempty"`
	Role       string            `json:"role,omitempty"`
	Author     *model.Author     `json:"author,omitempty"`
	Text       string            `json:"text,omitempty"`
}
