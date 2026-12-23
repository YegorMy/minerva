package main

import (
	"context"
	"fmt"
	"time"

	"github.com/YegorMy/minerva/model"
)

// Keep the wire bounds as strings until the owner can apply its own calendar.
type sourceSearchParams struct {
	model.SearchQuery
	From  *string `json:"from,omitempty"`
	Until *string `json:"until,omitempty"`
}

type sourceTimelineParams struct {
	model.SourceTimelineRequest
	From  *string `json:"from,omitempty"`
	Until *string `json:"until,omitempty"`
}

func (p sourceSearchParams) query(zone string) (model.SearchQuery, error) {
	q := p.SearchQuery
	var err error
	q.From, q.Until, q.Calendar, err = sourceBounds(p.From, p.Until, zone)
	return q, err
}

func (p sourceTimelineParams) query(zone string) (model.SourceTimelineRequest, error) {
	q := p.SourceTimelineRequest
	var err error
	q.From, q.Until, q.Calendar, err = sourceBounds(p.From, p.Until, zone)
	return q, err
}

func sourceBounds(from, until *string, zone string) (start, end *time.Time, calendar *time.Location, err error) {
	parse := func(raw *string, upper bool) (*time.Time, error) {
		if raw == nil {
			return nil, nil
		}
		invalid := model.ErrSourceFrom
		if upper {
			invalid = model.ErrSourceUntil
		}
		if len(*raw) != len(time.DateOnly) {
			t, err := time.Parse(time.RFC3339Nano, *raw)
			if err != nil {
				return nil, invalid
			}
			return &t, nil
		}
		if calendar == nil {
			calendar = time.Local
			if zone != "" {
				var err error
				calendar, err = time.LoadLocation(zone)
				if err != nil {
					return nil, model.ErrReadTimeZone
				}
			}
		}
		d, err := time.Parse(time.DateOnly, *raw)
		if err != nil {
			return nil, invalid
		}
		if upper {
			d = d.AddDate(0, 0, 1)
		}
		t := model.StartOfSourceDay(d, calendar)
		return &t, nil
	}
	start, err = parse(from, false)
	if err == nil {
		end, err = parse(until, true)
	}
	return
}

type mcpSourceTimeline struct {
	sourceTimelineParams
	CurrentConversation bool `json:"current_conversation,omitempty"`
}

// current_conversation exists only in MCP; the owner receives a normal scope.
func (o mcpOwner) sourceTimeline(ctx context.Context, in mcpSourceTimeline) (any, error) {
	p := in.sourceTimelineParams
	if in.CurrentConversation {
		if p.Scope.HasAnchor() {
			return nil, fmt.Errorf("%w: choose either current_conversation=true or a scope anchor", model.ErrInvalid)
		}
		id, err := o.resolveConversationID(p.SpaceID, nil, true)
		if err != nil {
			return nil, err
		}
		p.Scope.ConversationID = id
	}
	return o.call(ctx, "source.timeline", p)
}
