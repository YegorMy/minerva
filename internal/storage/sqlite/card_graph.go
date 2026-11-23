package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aluna/minerva/model"
)

type graphCard struct {
	model.CardHeader
	body model.CardBody[string]
}
type graphEvent struct {
	id, conv string
	at       int64
}
type graphBasis struct {
	graphEvent
	revision int64
	human    bool
}
type graphAlias struct {
	id, base string
	exact    bool
}
type dayMass struct {
	day   int64
	count int
	mass  float64
}
type mentionGroup struct {
	words   []string
	buckets []dayMass
	today   []int64
	events  []graphEvent
}
type graphUse struct {
	conversation, show, read string
	at, ordinal              int64
}

func (u graphUse) before(other graphUse) bool {
	return u.ordinal < other.ordinal || (u.ordinal == other.ordinal && u.read < other.read)
}

type graphMark struct{ ctx, anchor, conv string }
type markedMention struct {
	event graphEvent
	words string
	marks []graphMark
}
type cardGraph struct {
	space                                             string
	version, day                                      int64
	cards                                             map[string]*graphCard
	redirect, contextIDs, contextNames, contextLabels map[string]string
	evidence                                          map[string]graphBasis
	lex                                               cardLexicon
	aliases                                           map[string][]graphAlias
	groups                                            map[string]*mentionGroup
	// Explicit source IDs need membership in the mention index to avoid double counting.
	sourceWords map[string]string
	uses        map[cardPath][]graphUse
	marked      map[string]*markedMention
}

func (g *cardGraph) canonical(id string) string {
	if dst := g.redirect[id]; dst != "" {
		return dst
	}
	return id
}
func (g *cardGraph) canonPath(p cardPath) cardPath {
	p.To = g.canonical(p.To)
	if p.Kind == "link" {
		p.From = g.canonical(p.From)
	} else if p.Kind == "context" && g.contextIDs[p.From] != "" {
		p.From = g.contextIDs[p.From]
	}
	return p
}
func graphRows(ctx context.Context, q querier, stmt string, args []any, each func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
func (g *cardGraph) addCard(c *graphCard) {
	g.cards[c.ID] = c
	for _, alias := range append([]string{c.Title}, c.body.Aliases...) {
		forms := cardNameForms(alias)
		for i, key := range forms {
			g.lex.add(key)
			g.aliases[key] = append(g.aliases[key], graphAlias{c.ID, forms[0], i == 0})
		}
	}
}
func loadCardGraph(ctx context.Context, q querier, space string, version, day int64, gated bool) (*cardGraph, error) {
	g := &cardGraph{space: space, version: version, day: day, cards: map[string]*graphCard{}, redirect: map[string]string{}, evidence: map[string]graphBasis{}, aliases: map[string][]graphAlias{}, contextIDs: map[string]string{}, contextNames: map[string]string{}, contextLabels: map[string]string{}, groups: map[string]*mentionGroup{}, sourceWords: map[string]string{}, uses: map[cardPath][]graphUse{}, marked: map[string]*markedMention{}}
	if version == 0 {
		return g, nil
	}
	args := []any{space}
	err := graphRows(ctx, q, `SELECT c.id,c.head,c.kind,v.title,v.body,coalesce(c.merged_into,'') FROM memory_cards c JOIN card_revisions v ON v.card_id=c.id AND v.revision=c.head WHERE c.space_id=? AND v.publication='published'`, args, func(r *sql.Rows) error {
		c := new(graphCard)
		var raw []byte
		var dst string
		if err := r.Scan(&c.ID, &c.Revision, &c.Kind, &c.Title, &raw, &dst); err != nil {
			return err
		}
		if dst != "" {
			g.redirect[c.ID] = dst
			return nil
		}
		if err := json.Unmarshal(raw, &c.body); err != nil {
			return err
		}
		g.addCard(c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(g.cards) == 0 {
		return g, nil
	}
	// Load only metadata from accessible, retained source revisions; no quote or
	// historical message text is retained in the graph.
	err = graphRows(ctx, q, `SELECT b.id,e.id,c.id,r.revision,r.body->>'$.role',r.body->>'$.kind',r.body->>'$.occurred_at',r.body->>'$.source_time',coalesce(m.words,'')
	FROM card_evidence b JOIN events e ON e.id=b.source->>'$.ref.event_id' AND e.deleted=0
	JOIN conversations c ON c.id=e.conversation_id AND c.space_id=b.space_id AND c.deleted=0
	JOIN event_revisions r ON r.event_id=e.id AND r.revision=b.source->>'$.ref.revision'
	LEFT JOIN card_mentions m ON m.event=e.id
	WHERE b.space_id=? AND b.state='verified' AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id)`, args, func(r *sql.Rows) error {
		var key, words string
		var e graphBasis
		var at, st sql.NullString
		var ev model.Event
		if err := r.Scan(&key, &e.id, &e.conv, &e.revision, &ev.Role, &ev.Kind, &at, &st, &words); err != nil {
			return err
		}
		if at.Valid {
			t, err := time.Parse(time.RFC3339Nano, at.String)
			if err != nil {
				return err
			}
			ev.OccurredAt = &t
		}
		if st.Valid {
			if err := json.Unmarshal([]byte(st.String), &ev.SourceTime); err != nil {
				return err
			}
		}
		e.at, e.human = eventStamp(ev), humanCardEvent(ev)
		g.evidence[key] = e
		g.sourceWords[e.id] = words
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = graphRows(ctx, q, `SELECT id,coalesce(merged_into,id),name FROM owner_contexts WHERE space_id=?`, args, func(r *sql.Rows) error {
		var id, dst, name string
		if err := r.Scan(&id, &dst, &name); err != nil {
			return err
		}
		g.contextIDs[id] = dst
		if id == dst {
			g.contextLabels[id] = name
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = graphRows(ctx, q, "SELECT normalized,context_id FROM owner_context_names WHERE space_id=?", args, func(r *sql.Rows) error {
		var k, id string
		if err := r.Scan(&k, &id); err != nil {
			return err
		}
		g.contextNames[k] = g.contextIDs[id]
		return nil
	})
	if err != nil {
		return nil, err
	}
	ready := map[string]bool{}
	err = graphRows(ctx, q, "SELECT term FROM card_term_work WHERE space=? AND cursor>=stop", args, func(r *sql.Rows) error {
		var k string
		if err := r.Scan(&k); err != nil {
			return err
		}
		ready[k] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = graphRows(ctx, q, "SELECT words,day,n,mass FROM card_mention_mass WHERE space=?", args, func(r *sql.Rows) error {
		var k string
		var b dayMass
		if err := r.Scan(&k, &b.day, &b.count, &b.mass); err != nil {
			return err
		}
		m := g.groups[k]
		if m == nil {
			var words []string
			if err := json.Unmarshal([]byte(k), &words); err != nil {
				return err
			}
			m = &mentionGroup{}
			for _, w := range words {
				if ready[w] {
					m.words = append(m.words, w)
				}
			}
			g.groups[k] = m
		}
		m.buckets = append(m.buckets, b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	filter := " AND day=?"
	dates := []any{space, day}
	if gated {
		filter = ""
		dates = args
	}
	err = graphRows(ctx, q, "SELECT words,event,conversation,stamp FROM card_mentions WHERE space=?"+filter, dates, func(r *sql.Rows) error {
		var k string
		var e graphEvent
		if err := r.Scan(&k, &e.id, &e.conv, &e.at); err != nil {
			return err
		}
		if m := g.groups[k]; m != nil {
			if gated {
				m.events = append(m.events, e)
			} else {
				m.today = append(m.today, e.at)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = graphRows(ctx, q, `SELECT m.event,m.conversation,m.stamp,m.words,h.context_id,h.event_id FROM owner_context_marks h
	JOIN events anchor ON anchor.id=h.event_id AND anchor.deleted=0 AND anchor.current_revision=h.event_revision
	JOIN card_mentions m ON m.conversation=h.conversation_id AND m.space=h.space_id AND (h.scope='conversation' OR m.event=h.event_id)
	WHERE h.space_id=? AND h.active=1 AND NOT EXISTS(SELECT 1 FROM owner_context_marks newer WHERE newer.id=h.id AND newer.revision>h.revision)`, args, func(r *sql.Rows) error {
		var e graphEvent
		var k, cid, anchor string
		if err := r.Scan(&e.id, &e.conv, &e.at, &k, &cid, &anchor); err != nil {
			return err
		}
		m := g.marked[e.id]
		if m == nil {
			m = &markedMention{event: e, words: k}
			g.marked[e.id] = m
		}
		m.marks = append(m.marks, graphMark{g.contextIDs[cid], anchor, e.conv})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err = g.loadUses(ctx, q, gated); err != nil {
		return nil, err
	}
	return g, nil
}
func (g *cardGraph) loadUses(ctx context.Context, q querier, gated bool) error {
	// Order within a turn is source ordinal, even when the two records arrive
	// in different import batches or when a receipt names a pre-merge card.
	first := map[cardPath]map[string]graphUse{}
	projection := "card_use_first"
	if gated {
		projection = "card_use_pairs" // the first receipt can be hidden from this reader
	}
	err := graphRows(ctx, q, "SELECT path,shown,opened,conversation,stamp,ordinal,card FROM "+projection+" WHERE space=?", []any{g.space}, func(r *sql.Rows) error {
		var id, card string
		var u graphUse
		if err := r.Scan(&id, &u.show, &u.read, &u.conversation, &u.at, &u.ordinal, &card); err != nil {
			return err
		}
		p, ok := unpackCardPath(id)
		if !ok {
			return nil
		}
		p = g.canonPath(p)
		if g.canonical(card) != p.To {
			return nil
		}
		if gated {
			g.uses[p] = append(g.uses[p], u)
			return nil
		}
		if first[p] == nil {
			first[p] = map[string]graphUse{}
		}
		old, ok := first[p][u.conversation]
		if !ok || u.before(old) {
			first[p][u.conversation] = u
		}
		return nil
	})
	if err != nil {
		return err
	}
	for p, byConv := range first {
		for _, u := range byConv {
			g.uses[p] = append(g.uses[p], u)
		}
	}
	return nil
}
func (s *Store) surfaceGraph(ctx context.Context, q querier, space string, now time.Time) (*cardGraph, error) {
	var version int64
	err := q.QueryRowContext(ctx, "SELECT version FROM card_graph_versions WHERE space=?", space).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	day := now.UTC().Truncate(24 * time.Hour).Unix()
	s.cardCacheMu.Lock()
	defer s.cardCacheMu.Unlock()
	if g := s.cardCache[space]; g != nil && g.version == version && g.day == day {
		return g, nil
	}
	g, err := loadCardGraph(ctx, q, space, version, day, s.gate != nil)
	if err != nil {
		return nil, fmt.Errorf("load card graph: %w", err)
	}
	if s.cardCache == nil {
		s.cardCache = map[string]*cardGraph{}
	}
	s.cardCache[space] = g
	return g, nil
}
