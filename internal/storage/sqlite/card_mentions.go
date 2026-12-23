package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/YegorMy/minerva/model"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

type cardLexicon struct {
	key  string
	next map[string]*cardLexicon
}

func (v *cardLexicon) add(key string) {
	for _, w := range strings.Fields(key) {
		if v.next == nil {
			v.next = map[string]*cardLexicon{}
		}
		if v.next[w] == nil {
			v.next[w] = new(cardLexicon)
		}
		v = v.next[w]
	}
	v.key = key
}
func cardTokenChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

type cardToken struct {
	key        string
	start, end int
}

func cardTokens(text string) []cardToken {
	// Tokenize the normalized spelling. Keep the byte span in the caller's
	// original string, including for names containing compatibility characters.
	var starts, ends []int
	if !norm.NFKC.IsNormalString(text) {
		var normalized strings.Builder
		var iter norm.Iter
		iter.InitString(norm.NFKC, text)
		for !iter.Done() {
			start := iter.Pos()
			part := iter.Next()
			normalized.Write(part)
			for range len(part) {
				starts = append(starts, start)
				ends = append(ends, iter.Pos())
			}
		}
		text = normalized.String()
	}
	var out []cardToken
	fold := cases.Fold()
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		key := strings.ReplaceAll(fold.String(text[start:end]), "ё", "е")
		lo, hi := start, end
		if len(starts) > 0 {
			lo, hi = starts[start], ends[end-1]
		}
		out = append(out, cardToken{key, lo, hi})
		start = -1
	}
	for i, r := range text {
		if cardTokenChar(r) {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(text))
	return out
}
func (v *cardLexicon) match(text string, hit func(key, form string)) {
	t := cardTokens(text)
	for i := range t {
		p := v
		for j := i; j < len(t); j++ {
			p = p.next[t[j].key]
			if p == nil {
				break
			}
			if p.key != "" {
				hit(p.key, text[t[i].start:t[j].end])
			}
		}
	}
}

func eventStamp(e model.Event) int64 {
	if e.OccurredAt != nil {
		return e.OccurredAt.Unix()
	}
	if t, ok := e.SourceTime.DayTime(); ok {
		return t.Unix()
	}
	return unknownCardTime
}

const unknownCardTime int64 = math.MinInt64

func humanCardEvent(e model.Event) bool {
	return e.Role == "user" && model.VisibleEvent(e.Role, e.Kind)
}
func (v *cardLexicon) words(e model.Event) []string {
	if !humanCardEvent(e) {
		return nil
	}
	set := map[string]bool{}
	for _, p := range e.Parts {
		if p.Kind == "text" || p.Kind == "audio_transcription" {
			v.match(p.Text, func(key, _ string) { set[key] = true })
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
func storeCardWords(ctx context.Context, q querier, space string, e model.Event, words []string) error {
	if len(words) == 0 {
		return nil
	}
	raw, err := json.Marshal(words)
	if err != nil {
		return err
	}
	stamp := eventStamp(e)
	day := stamp
	mass := 0.
	if stamp != unknownCardTime {
		day = time.Unix(stamp, 0).UTC().Truncate(24 * time.Hour).Unix()
		mass = math.Exp2(float64(stamp-day) / (86400 * 60))
	}
	// Backfill and live import can see the same revision. Replace only a changed signature.
	var previous string
	err = q.QueryRowContext(ctx, "SELECT words FROM card_mentions WHERE event=?", e.ID).Scan(&previous)
	if err == nil && previous == string(raw) {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if _, err = q.ExecContext(ctx, "DELETE FROM card_mentions WHERE event=?", e.ID); err != nil {
			return err
		}
	}
	_, err = q.ExecContext(ctx, "INSERT INTO card_mentions VALUES(?,?,?,?,?,?,?,?)", e.ID, space, e.ConversationID, e.Revision, string(raw), stamp, day, mass)
	return err
}
func cardVocabulary(ctx context.Context, q querier, space string) (*cardLexicon, error) {
	v := new(cardLexicon)
	rows, err := q.QueryContext(ctx, "SELECT DISTINCT name FROM card_alias_keys WHERE space_id=?", space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		v.add(key)
	}
	return v, rows.Err()
}

// Each new spelling gets a durable high-water mark. Already imported messages
// are visited in short batches; concurrent imports index new revisions inline.
func (s *Store) advanceCardTerms(ctx context.Context) (bool, error) {
	more := false
	err := s.txn(ctx, "card.index", func(q querier) error {
		var space string
		var cursor int64
		err := q.QueryRowContext(ctx, "SELECT space,cursor FROM card_term_work WHERE cursor<stop ORDER BY space,cursor LIMIT 1").Scan(&space, &cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var stop int64
		if err = q.QueryRowContext(ctx, "SELECT min(stop) FROM card_term_work WHERE space=? AND cursor=? AND cursor<stop", space, cursor).Scan(&stop); err != nil {
			return err
		}
		end := min(stop, cursor+256)
		pending := map[string]bool{}
		rows, err := q.QueryContext(ctx, "SELECT term FROM card_term_work WHERE space=? AND cursor=? AND cursor<stop", space, cursor)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return err
			}
			pending[k] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		v, err := cardVocabulary(ctx, q, space)
		if err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT r.body,e.current_revision FROM events e JOIN conversations c ON c.id=e.conversation_id JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
		WHERE e.rowid>? AND e.rowid<=? AND e.deleted=0 AND c.deleted=0 AND c.space_id=? AND json_extract(r.body,'$.role')='user'
		AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id)`, cursor, end, space)
		if err != nil {
			return err
		}
		type hit struct {
			e     model.Event
			words []string
		}
		var batch []hit
		for rows.Next() {
			var raw []byte
			var rev int64
			if err := rows.Scan(&raw, &rev); err != nil {
				rows.Close()
				return err
			}
			var e model.Event
			if err := json.Unmarshal(raw, &e); err != nil {
				rows.Close()
				return err
			}
			words := v.words(e)
			if slices.ContainsFunc(words, func(k string) bool { return pending[k] }) {
				e.Revision = rev
				e.Parts = nil
				batch = append(batch, hit{e, words})
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, h := range batch {
			if err := storeCardWords(ctx, q, space, h.e, h.words); err != nil {
				return err
			}
		}
		_, err = q.ExecContext(ctx, "UPDATE card_term_work SET cursor=? WHERE space=? AND cursor=? AND cursor<stop", end, space, cursor)
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, "UPDATE card_graph_versions SET version=version+1 WHERE space=? AND EXISTS (SELECT 1 FROM card_term_work WHERE space=? AND stop=? AND cursor=stop)", space, space, end)
		more = true
		return err
	})
	return more, err
}

func (s *Store) RunCardIndex(ctx context.Context, report func(error)) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for ctx.Err() == nil {
		for ctx.Err() == nil {
			more, err := s.advanceCardTerms(ctx)
			if err != nil {
				if ctx.Err() == nil {
					report(err)
				}
				break
			}
			if !more {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.cardWake:
		case <-tick.C:
		}
	}
}
