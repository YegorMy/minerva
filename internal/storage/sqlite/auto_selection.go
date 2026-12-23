package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

// AutoSelection decides, for one requested area, which source fragments an automatic quote may
// come from (PRD "Одно правило принадлежности"). Areas, marks and segments are read now, in one
// snapshot, so a change since the last query shows at once and no vector has to be rebuilt.
func (s *Store) AutoSelection(ctx context.Context, auth model.Auth, space, contextID string) (*storage.AutoSelection, error) {
	if space == "" || contextID == "" {
		return nil, fmt.Errorf("space and area are required: %w", model.ErrInvalid)
	}
	var out *storage.AutoSelection
	err := s.readerSnapshot(ctx, func(q querier) error {
		// An unknown or unreadable area is an error, never an empty selection.
		active, err := s.authorizedOwnerContext(ctx, q, auth, space, contextID, policy.MemoryHistory)
		if err != nil {
			return err
		}
		g, err := readAreaGraph(ctx, q, space)
		if err != nil {
			return err
		}
		v, err := s.viewAreas(ctx, g, auth, space)
		if err != nil {
			return err
		}
		if !v.visible[active] {
			return model.ErrDenied
		}
		ids, err := v.memoAreas(ctx, active)
		if err != nil {
			return err
		}
		inside := make(map[string]bool, len(ids))
		for _, id := range ids {
			inside[id] = true
		}
		raw, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		// Segments hold the area as said; a merged area counts as its survivor.
		var segments []storage.AutoSegment
		err = graphRows(ctx, q, `SELECT s.conversation_id,s.first_ordinal,s.last_ordinal
 FROM journal_area_segments s JOIN owner_contexts c ON c.space_id=? AND c.id=s.area_id
 JOIN conversations v ON v.id=s.conversation_id AND v.space_id=? AND v.deleted=0
 WHERE coalesce(c.merged_into,c.id) IN (SELECT value FROM json_each(?))`, []any{space, space, string(raw)}, func(row *sql.Rows) error {
			var g storage.AutoSegment
			if err := row.Scan(&g.Conversation, &g.First, &g.Last); err != nil {
				return err
			}
			segments = append(segments, g)
			return nil
		})
		if err != nil {
			return err
		}
		// Live head marks only. Every mark of an event revision (point) or of a conversation must
		// lie inside the area, including marks of areas this reader cannot see.
		type revision struct {
			event string
			rev   int64
		}
		points, conversations := map[revision]bool{}, map[string]bool{}
		err = graphRows(ctx, q, "SELECT m.scope,m.conversation_id,m.event_id,m.event_revision,coalesce(c.merged_into,c.id),cv.provider"+markFrom+
			"JOIN conversations cv ON cv.id=m.conversation_id WHERE m.space_id=? AND m.active=1 AND "+markIsHead+" AND "+markHasLiveEvidence,
			[]any{space}, func(row *sql.Rows) error {
				var scope, conversation, event, area, provider string
				var rev int64
				if err := row.Scan(&scope, &conversation, &event, &rev, &area, &provider); err != nil {
					return err
				}
				switch {
				case scope == "point":
					k := revision{event, rev}
					was, seen := points[k]
					points[k] = (!seen || was) && inside[area]
				case provider != "aluna": // a whole-conversation mark never says where an Aluna row was said
					was, seen := conversations[conversation]
					conversations[conversation] = (!seen || was) && inside[area]
				}
				return nil
			})
		if err != nil {
			return err
		}
		var convs []string
		for id, ok := range conversations {
			if ok {
				convs = append(convs, id)
			}
		}
		var decisions []storage.AutoPoint
		for k, ok := range points {
			decisions = append(decisions, storage.AutoPoint{EventID: k.event, Revision: k.rev, Allow: ok})
		}
		out = storage.NewAutoSelection(active, segments, convs, decisions)
		return nil
	})
	return out, err
}

// autoDocuments is the SQL subquery of the document rowids a selection admits in generation gen.
// A point decision decides its event revision alone; the other rows come from the segments'
// ordinals and the admitted conversations. It starts from the selection, never from the index, and
// reads the slot's documents from evidence_coordinates (the spans with their slot, kept by
// triggers), so no index_documents row is touched. session_event_order holds live events only.
// The branches are disjoint in effect and only feed an IN, so UNION ALL needs no sort or dedup.
// CROSS JOIN pins the order: the planner otherwise scans the whole slot.
func autoDocuments(space, gen string, sel *storage.AutoSelection) (string, []any) {
	segments := make([][3]any, len(sel.Segments))
	for i, g := range sel.Segments {
		segments[i] = [3]any{g.Conversation, g.First, g.Last}
	}
	points := make([][3]any, len(sel.Points))
	for i, p := range sel.Points {
		points[i] = [3]any{p.EventID, p.Revision, p.Allow}
	}
	conversations := sel.Conversations
	if conversations == nil {
		conversations = []string{}
	}
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	slot := evidenceSlot(gen)
	return `WITH decided AS MATERIALIZED (SELECT json_extract(value,'$[0]') event_id,json_extract(value,'$[1]') rev,json_extract(value,'$[2]') ok FROM json_each(?))
 SELECT p.doc_rowid FROM json_each(?) g
 CROSS JOIN conversations c ON c.id=json_extract(g.value,'$[0]') AND c.space_id=? AND c.deleted=0
 CROSS JOIN session_event_order o ON o.conversation_id=c.id AND o.ordinal BETWEEN json_extract(g.value,'$[1]') AND json_extract(g.value,'$[2]')
 CROSS JOIN evidence_coordinates p ON p.slot=? AND p.event_id=o.event_id
 WHERE NOT EXISTS (SELECT 1 FROM decided x WHERE x.event_id=p.event_id AND x.rev=p.revision)
 UNION ALL
 SELECT p.doc_rowid FROM json_each(?) j
 CROSS JOIN conversations c ON c.id=j.value AND c.space_id=? AND c.deleted=0
 CROSS JOIN events e ON e.conversation_id=c.id AND e.deleted=0
 CROSS JOIN evidence_coordinates p ON p.slot=? AND p.event_id=e.id
 WHERE NOT EXISTS (SELECT 1 FROM decided x WHERE x.event_id=p.event_id AND x.rev=p.revision)
 UNION ALL
 SELECT p.doc_rowid FROM decided x
 CROSS JOIN events e ON e.id=x.event_id AND e.deleted=0
 CROSS JOIN conversations c ON c.id=e.conversation_id AND c.space_id=? AND c.deleted=0
 CROSS JOIN evidence_coordinates p ON p.slot=? AND p.event_id=e.id AND p.revision=x.rev
 WHERE x.ok=1`, []any{js(points), js(segments), space, slot, js(conversations), space, slot, space, slot}
}

func (s *Store) QueryAutoLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int, sel *storage.AutoSelection) (model.QueryPage, error) {
	if sel == nil || sel.ContextID == "" {
		return model.QueryPage{}, model.ErrInvalid
	}
	return s.queryLexical(ctx, auth, space, gen, query, k, nil, sel)
}

// QueryAutoVectors takes the k nearest among the admitted fragments: from a warm owner matrix when
// there is one, otherwise from vec0 with the same rule applied inside its KNN.
func (s *Store) QueryAutoVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int, sel *storage.AutoSelection) (model.QueryPage, error) {
	if sel == nil || sel.ContextID == "" {
		return model.QueryPage{}, model.ErrInvalid
	}
	return s.queryVectors(ctx, auth, space, gen, vec, k, nil, sel)
}

type autoRevision struct {
	event    string
	revision int64
}

// autoFilter is the selection as lookups built for one search, so a row costs a few map and
// binary-search steps. It states the rule of autoDocuments for the rows of a warm matrix: a point
// decision (yes or no) comes first, then an admitted conversation, then a journal segment.
type autoFilter struct {
	points        map[autoRevision]bool
	conversations map[string]bool
	segments      map[string][]storage.AutoSegment // sorted and joined by NewAutoSelection
}

func newAutoFilter(sel *storage.AutoSelection) *autoFilter {
	f := &autoFilter{points: make(map[autoRevision]bool, len(sel.Points)), conversations: make(map[string]bool, len(sel.Conversations)), segments: map[string][]storage.AutoSegment{}}
	for _, p := range sel.Points {
		f.points[autoRevision{p.EventID, p.Revision}] = p.Allow
	}
	for _, c := range sel.Conversations {
		f.conversations[c] = true
	}
	for _, g := range sel.Segments {
		f.segments[g.Conversation] = append(f.segments[g.Conversation], g)
	}
	return f
}

func (f *autoFilter) admits(s ownerSource) bool {
	if s.event == "" {
		return false
	}
	if allow, decided := f.points[autoRevision{s.event, s.revision}]; decided {
		return allow
	}
	if f.conversations[s.conversation] {
		return true
	}
	if !s.ordered {
		return false
	}
	segs := f.segments[s.conversation]
	i := sort.Search(len(segs), func(i int) bool { return segs[i].Last >= s.ordinal })
	return i < len(segs) && segs[i].First <= s.ordinal
}
