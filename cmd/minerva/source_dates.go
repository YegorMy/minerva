package main

import (
	"time"

	"aluna/minerva/model"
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
