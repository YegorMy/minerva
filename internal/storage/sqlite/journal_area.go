package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/model"
)

// Which area an Aluna journal row was said in (harness/JOURNAL.md, "area_select").
// The rows are read once, from the raw of the current revision: the role the adapter gave an
// event is not used, because it rewrites owner, aluna and agent. Each revision leaves one small
// mark, with no text; the segments of a conversation are folded from its marks in the order of
// session_event_order, so a new revision or a deletion re-folds the marks, never the raw.

type journalMark struct {
	op, turn, by string
	area         sql.NullString // NULL unknown, "" none
	name         string         // an old-format name, still to be resolved
}

// parseJournalMark reads the raw row of one event; ok is false when the row does not touch the area.
func parseJournalMark(raw []byte) (m journalMark, ok bool) {
	var j struct {
		Role, Kind string
		Turn       string `json:"turn_id"`
		Data       map[string]any
	}
	if json.Unmarshal(raw, &j) != nil {
		return m, false
	}
	str := func(m map[string]any, key string) (string, bool) { v, ok := m[key].(string); return v, ok }
	m.turn = j.Turn
	switch j.Role + "/" + j.Kind {
	case "owner/message":
		m.op = "in"
	case "aluna/message":
		m.op = "out"
	case "agent/message":
		m.op = "agent"
		pointers, _ := j.Data["pointers"].(map[string]any)
		if id, has := str(pointers, "area_id"); has {
			m.area = sql.NullString{String: id, Valid: true}
		}
	case "system/wake", "system/engine_turn":
		m.op = "begin"
	case "system/turn_completed", "system/turn_interrupted", "system/turn_failed":
		m.op = "end"
	case "system/area_select":
		id, has := str(j.Data, "context_id")
		if !has {
			return m, false
		}
		m.op, m.by, m.area = "pick", "owner", sql.NullString{String: id, Valid: true}
		if by, _ := str(j.Data, "by"); by != "" {
			m.by = by
		}
	case "system/window_start":
		m.op, m.by = "pick", "start"
		if id, _ := str(j.Data, "context_id"); id != "" {
			m.area = sql.NullString{String: id, Valid: true}
			break
		}
		if _, has := j.Data["context"]; !has { // no area and no name: a break, not a change
			break
		}
		// The name format: a name picks, an empty one changes nothing.
		if m.name, _ = str(j.Data, "context"); m.name == "" {
			return m, false
		}
	case "memory/context": // the new format has no name here: the table of contents says the ID
		if m.name, _ = str(j.Data, "context"); m.name == "" {
			return m, false
		}
		m.op, m.by = "pick", "old"
	case "system/context":
		name, has := str(j.Data, "context")
		if !has {
			return m, false
		}
		m.op, m.by, m.name = "pick", "old", name
		if name == "" {
			m.area = sql.NullString{Valid: true}
		}
	default:
		return m, false
	}
	return m, true
}

// resolveOldArea finds the area an old name meant, once: by its exact normalized name or alias in
// the space. Not exactly one such area is unknown.
func resolveOldArea(ctx context.Context, q querier, space, name string) (sql.NullString, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT n.context_id FROM owner_context_names n
 JOIN owner_contexts c ON c.id=n.context_id AND c.merged_into IS NULL
 WHERE n.space_id=? AND n.normalized=? LIMIT 2`, space, model.NormalizeContextName(name))
	if err != nil {
		return sql.NullString{}, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return sql.NullString{}, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) != 1 {
		return sql.NullString{}, err
	}
	return sql.NullString{String: ids[0], Valid: true}, nil
}

// storeJournalMark replaces the marks of an event by the one of its new revision. It says whether
// a mark was stored and whether an earlier one was dropped: a dropped one is a change of the past.
func storeJournalMark(ctx context.Context, q querier, space string, e model.Event, revision int64) (stored, replaced bool, err error) {
	res, err := q.ExecContext(ctx, "DELETE FROM journal_area_marks WHERE event_id=?", e.ID)
	if err != nil {
		return false, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, false, err
	}
	m, ok := parseJournalMark(e.Raw)
	if !ok {
		return false, n > 0, nil
	}
	return true, n > 0, insertJournalMark(ctx, q, space, e.ID, revision, e.ConversationID, m)
}

func insertJournalMark(ctx context.Context, q querier, space, event string, revision int64, conversation string, m journalMark) error {
	if m.name != "" {
		var err error
		if m.area, err = resolveOldArea(ctx, q, space, m.name); err != nil {
			return err
		}
	}
	_, err := q.ExecContext(ctx, "INSERT INTO journal_area_marks(event_id,revision,conversation_id,op,turn_id,by,area_id) VALUES(?,?,?,?,?,?,?)",
		event, revision, conversation, m.op, m.turn, m.by, m.area)
	return err
}

// backfillJournalAreas fills the marks and segments of the store from the current revisions of
// live Aluna events, in the transaction of migration 039. Names are resolved by the graph as it is.
func backfillJournalAreas(ctx context.Context, q querier) error {
	type found struct {
		event, conversation, space string
		revision                   int64
		m                          journalMark
	}
	rows, err := q.QueryContext(ctx, `SELECT e.id,r.revision,e.conversation_id,c.space_id,r.raw
 FROM conversations c CROSS JOIN events e ON e.conversation_id=c.id AND e.deleted=0
 CROSS JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 WHERE c.provider='aluna' AND c.deleted=0`)
	if err != nil {
		return err
	}
	var marks []found
	conversations := map[string]bool{}
	for rows.Next() {
		var f found
		var raw []byte
		if err := rows.Scan(&f.event, &f.revision, &f.conversation, &f.space, &raw); err != nil {
			rows.Close()
			return err
		}
		var ok bool
		if f.m, ok = parseJournalMark(raw); ok {
			marks = append(marks, f)
			conversations[f.conversation] = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, f := range marks {
		if err := insertJournalMark(ctx, q, f.space, f.event, f.revision, f.conversation, f.m); err != nil {
			return err
		}
	}
	for conversation := range conversations {
		if err := rebuildJournalAreas(ctx, q, conversation); err != nil {
			return err
		}
	}
	return nil
}

// areaState is where the fold of a conversation stood at its last settled point: a mark after
// which no turn is open. Everything up to it is final, so the fold goes on from there.
type areaState struct {
	ordinal int64
	cur     sql.NullString // the area in force; NULL unknown, "" none
	later   *sql.NullString
	seed    areaSegment // the segment the next row may join; area "" after a break
}

// rebuildJournalAreas folds the marks of one conversation from the start, for a change of its past.
func rebuildJournalAreas(ctx context.Context, q querier, conversation string) error {
	for _, table := range []string{"journal_area_segments", "journal_area_state"} {
		if _, err := q.ExecContext(ctx, "DELETE FROM "+table+" WHERE conversation_id=?", conversation); err != nil {
			return err
		}
	}
	return continueJournalAreas(ctx, q, conversation)
}

// appendsJournalAreas says whether the rows of the events all come after the settled point.
func appendsJournalAreas(ctx context.Context, q querier, conversation string, events []string) (bool, error) {
	for _, id := range events {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM session_event_order o JOIN journal_area_state s ON s.conversation_id=o.conversation_id
 WHERE o.event_id=? AND o.ordinal>0 AND o.ordinal<=s.ordinal`, id).Scan(&n); err != nil || n > 0 {
			return false, err
		}
	}
	return true, nil
}

// continueJournalAreas folds the marks after the settled point of the conversation, which are read
// in the order of session_event_page, and writes the segments from there. The segments before it are not touched.
func continueJournalAreas(ctx context.Context, q querier, conversation string) error {
	var st areaState
	var laterSet bool
	var laterArea sql.NullString
	err := q.QueryRowContext(ctx, `SELECT ordinal,cur_area,later_set,later_area,seed_first,seed_last,seed_area
 FROM journal_area_state WHERE conversation_id=?`, conversation).Scan(&st.ordinal, &st.cur, &laterSet, &laterArea, &st.seed.first, &st.seed.last, &st.seed.area)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if laterSet {
		st.later = &laterArea
	}
	rows, err := q.QueryContext(ctx, `SELECT o.ordinal,m.op,m.turn_id,m.by,m.area_id FROM session_event_order o
 CROSS JOIN events e ON e.id=o.event_id AND e.deleted=0
 CROSS JOIN journal_area_marks m ON m.event_id=e.id AND m.revision=e.current_revision
 WHERE o.conversation_id=? AND o.ordinal>? ORDER BY o.ordinal,e.id`, conversation, st.ordinal)
	if err != nil {
		return err
	}
	var marks []areaFold
	for rows.Next() {
		var m areaFold
		if err := rows.Scan(&m.ordinal, &m.op, &m.turn, &m.by, &m.area); err != nil {
			rows.Close()
			return err
		}
		marks = append(marks, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	segments, end := foldAreaSegments(marks, st)
	// What lies after the settled point may still change: it is written again. The seed is the
	// one older segment that may grow or shrink; the upsert compares it with the stored end and
	// leaves a segment that did not change alone.
	if _, err := q.ExecContext(ctx, "DELETE FROM journal_area_segments WHERE conversation_id=? AND first_ordinal>?", conversation, st.ordinal); err != nil {
		return err
	}
	for _, s := range segments {
		if _, err := q.ExecContext(ctx, `INSERT INTO journal_area_segments(conversation_id,first_ordinal,last_ordinal,area_id) VALUES(?,?,?,?)
 ON CONFLICT(conversation_id,first_ordinal) DO UPDATE SET last_ordinal=excluded.last_ordinal
 WHERE journal_area_segments.last_ordinal<>excluded.last_ordinal`,
			conversation, s.first, s.last, s.area); err != nil {
			return err
		}
	}
	var later sql.NullString
	if end.later != nil {
		later = *end.later
	}
	_, err = q.ExecContext(ctx, `INSERT OR REPLACE INTO journal_area_state(conversation_id,ordinal,cur_area,later_set,later_area,seed_first,seed_last,seed_area)
 VALUES(?,?,?,?,?,?,?,?)`, conversation, end.ordinal, end.cur, end.later != nil, later, end.seed.first, end.seed.last, end.seed.area)
	return err
}

type areaFold struct {
	ordinal      int64
	op, turn, by string
	area         sql.NullString
}

type areaSegment struct {
	first, last int64
	area        string
}

// foldAreaSegments walks the marks in the order of the journal and says in which area each said
// row was, as the harness stood: an answer in the area at its record; an owner input in the area
// of its record, in that of an open choice that follows it, or, once its turn has ended, in the
// last choice Aluna made in that turn. A choice of the owner in the middle of a turn waits for the
// next input. Rows with no known area break a segment; neighbours of one area join.
// It goes on from a settled state, with the marks after it, and gives the segments from the seed
// on and the state at the last settled point of these marks (the given one if there is none).
func foldAreaSegments(marks []areaFold, start areaState) ([]areaSegment, areaState) {
	ended, picked := map[string]bool{}, map[string]sql.NullString{}
	for _, m := range marks {
		switch {
		case m.op == "end":
			ended[m.turn] = true
		case m.op == "pick" && m.by == "aluna":
			picked[m.turn] = m.area
		}
	}
	type said struct {
		ordinal int64
		area    sql.NullString
		input   string // the turn of an owner input
	}
	var rows []said
	cur, later := start.cur, start.later // unknown until the first choice
	open := map[string]bool{}
	fresh := -1 // the owner input whose turn has not answered yet
	begin := func(turn string) {
		if later != nil {
			cur, later = *later, nil
		}
		open[turn] = true
	}
	settled, kept := start, 0 // the state after the last mark with no open turn, and the rows before it
	for _, m := range marks {
		switch m.op {
		case "in":
			begin(m.turn)
			rows, fresh = append(rows, said{m.ordinal, cur, m.turn}), len(rows)
		case "begin":
			begin(m.turn)
		case "agent":
			begin(m.turn)
			rows = append(rows, said{ordinal: m.ordinal, area: m.area})
		case "out":
			rows = append(rows, said{ordinal: m.ordinal, area: cur})
			if fresh >= 0 && rows[fresh].input == m.turn {
				fresh = -1
			}
		case "end":
			delete(open, m.turn)
			if fresh >= 0 && rows[fresh].input == m.turn {
				fresh = -1
			}
		case "pick":
			switch {
			case m.by == "open" && fresh >= 0:
				rows[fresh].area = m.area
				fallthrough
			case m.by != "owner" && m.by != "old" || len(open) == 0:
				cur, later = m.area, nil
			default: // between the words of a turn: the next input is the first it holds for
				later = &m.area
			}
		}
		if len(open) == 0 && fresh < 0 {
			settled, kept = areaState{ordinal: m.ordinal, cur: cur, later: later}, len(rows)
		}
	}
	var out []areaSegment
	joined := "" // the area of the segment the next row may join
	if start.seed.area != "" {
		out, joined = []areaSegment{start.seed}, start.seed.area
	}
	for i, r := range rows {
		if i == kept && joined != "" {
			settled.seed = out[len(out)-1]
		}
		if r.input != "" {
			if p, ok := picked[r.input]; ok {
				r.area = p
			}
			if !ended[r.input] {
				r.area = sql.NullString{}
			}
		}
		switch {
		case r.area.String == "": // unknown or none: a break
			joined = ""
		case joined == r.area.String:
			out[len(out)-1].last = r.ordinal
		default:
			out, joined = append(out, areaSegment{r.ordinal, r.ordinal, r.area.String}), r.area.String
		}
	}
	if kept == len(rows) && joined != "" {
		settled.seed = out[len(out)-1]
	}
	return out, settled
}
