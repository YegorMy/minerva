package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// Only one explicitly selected source is read. No text/raw payload enters the DTO.
func (s *Store) nodeDays(ctx context.Context, c querier, auth model.Auth, space string, source nodeSource, zone string) ([]model.Node, int, []model.SourceRef, error) {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, 0, nil, model.ErrInvalid
	}
	rows, err := c.QueryContext(ctx, `SELECT e.id,e.current_revision,COALESCE(json_extract(r.body,'$.ordinal'),0),
 json_extract(r.body,'$.occurred_at'),json_extract(r.body,'$.source_time') FROM events e
 LEFT JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 WHERE e.conversation_id=? AND e.deleted=0`, source.id)
	if err != nil {
		return nil, 0, nil, err
	}
	type record struct {
		ref     model.SourceRef
		ordinal int64
		day     string
	}
	var records []record
	for rows.Next() {
		r := record{day: "unknown"}
		var at, sourceTime sql.NullString
		if err = rows.Scan(&r.ref.EventID, &r.ref.Revision, &r.ordinal, &at, &sourceTime); err != nil {
			break
		}
		if at.Valid {
			if t, e := time.Parse(time.RFC3339Nano, at.String); e == nil {
				r.day = t.In(loc).Format("2006-01-02")
			}
		} else if sourceTime.Valid {
			var st model.SourceTime
			if json.Unmarshal([]byte(sourceTime.String), &st) == nil {
				if st.Day() {
					r.day = st.At
				} else if st.Precision == model.SourceTimeInstant {
					if t, e := time.Parse(time.RFC3339Nano, st.At); e == nil {
						r.day = t.In(loc).Format("2006-01-02")
					}
				}
			}
		}
		records = append(records, r)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, 0, nil, err
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].ordinal != records[j].ordinal {
			return records[i].ordinal < records[j].ordinal
		}
		return records[i].ref.EventID < records[j].ref.EventID
	})
	groups := map[string]*model.Node{}
	for _, r := range records {
		if err := s.authorize(ctx, auth, space, policy.SourceRead, r.ref.EventID); err != nil {
			return nil, 0, nil, err // no falsely complete calendar made from a denied subset
		}
		n := groups[r.day]
		if n == nil {
			label := r.day
			if label == "unknown" {
				label = "Unknown date"
			}
			v := nodeSummary(model.NodeRef{Kind: "day", SourceID: source.id, Day: r.day, Zone: zone}, label, []nodeSource{source})
			v.RecordCount = new(int)
			n = &v
			groups[r.day] = n
		}
		*n.RecordCount++
		if len(n.Anchors) == 0 {
			n.Anchors = append(n.Anchors, r.ref)
		} else if len(n.Anchors) == 1 {
			n.Anchors = append(n.Anchors, r.ref)
		} else {
			n.Anchors[1] = r.ref
		}
	}
	var days []model.Node
	for _, n := range groups {
		days = append(days, *n)
	}
	var anchors []model.SourceRef
	if len(records) > 0 {
		anchors = append(anchors, records[0].ref)
		if len(records) > 1 {
			anchors = append(anchors, records[len(records)-1].ref)
		}
	}
	return days, len(records), anchors, nil
}
