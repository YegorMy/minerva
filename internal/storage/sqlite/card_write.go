package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func (c *wctx) bindBases(ctx context.Context, m model.CardMutation, at model.CardPath, bases []model.CardBasis) ([]string, error) {
	out := make([]string, 0, len(bases))
	for i, b := range bases {
		id, err := c.cardEvidence(ctx, m, b)
		if err != nil {
			return nil, refusedSource(at.At(i), err)
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// refusedSource puts the request path on a refusal of one source. Other failures
// pass unchanged.
func refusedSource(at model.CardPath, err error) error {
	switch {
	case errors.Is(err, errSourceQuote):
		return at.Refuse(err, "the quote differs from the source")
	case errors.Is(err, errSourceSpan):
		return at.Refuse(err, "the span does not fit the source message")
	case errors.Is(err, errSourceRole):
		return at.Refuse(err, "only a user or assistant message can be a source")
	case errors.Is(err, model.ErrNotFound), errors.Is(err, model.ErrDenied), errors.Is(err, model.ErrDeleted):
		return at.Refuse(err, "the source message is not available")
	case model.TaskFieldRule(err) != "":
		return at.Refuse(err, "")
	}
	return err
}

// newCardLink checks a link that this write adds and returns its current target.
func (c *wctx) newCardLink(ctx context.Context, self, selfKind, kind, target string) (string, error) {
	id, targetKind, err := c.s.cardLinkTarget(ctx, c.tx, c.auth, c.space, kind, target)
	if err != nil {
		return "", err
	}
	if id == self || (kind == "participant" && targetKind == selfKind) || ((kind == "relative" || kind == "colleague") && (targetKind != "person" || selfKind != "person")) {
		return "", model.ErrInvalid
	}
	return id, nil
}

func (c *wctx) cardBody(ctx context.Context, m model.CardMutation) (model.CardBody[string], error) {
	b := model.CardBody[string]{Publication: "draft", Aliases: append([]string{}, m.Aliases...), Date: m.Date, EventStatus: m.EventStatus, Lines: []model.CardLine[string]{}, Links: []model.CardLink[string]{}}
	if m.Action == "publish" {
		b.Publication = "published"
	}
	var err error
	var root model.CardPath
	b.Sources, err = c.bindBases(ctx, m, root.Field("sources"), m.Sources)
	if err != nil {
		return b, err
	}
	for i, line := range m.Lines {
		ids, err := c.bindBases(ctx, m, root.Field("lines").At(i).Field("sources"), line.Sources)
		if err != nil {
			return b, err
		}
		b.Lines = append(b.Lines, model.CardLine[string]{Text: line.Text, Sources: ids})
	}
	for i, link := range m.Links {
		id, err := c.newCardLink(ctx, m.ID, m.Kind, link.Kind, link.TargetID)
		if err != nil {
			return b, err
		}
		ids, err := c.bindBases(ctx, m, root.Field("links").At(i).Field("sources"), link.Sources)
		if err != nil {
			return b, err
		}
		b.Links = append(b.Links, model.CardLink[string]{Kind: link.Kind, TargetID: id, Sources: ids})
	}
	return b, nil
}

func (c *wctx) checkCardNames(ctx context.Context, r model.CardWrite, keys []string) error {
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	rows, err := c.tx.QueryContext(ctx, `SELECT DISTINCT card_id FROM card_alias_keys
	WHERE space_id=? AND kind=? AND card_id<>? AND name IN (SELECT value FROM json_each(?)) ORDER BY card_id`, c.space, r.Kind, r.ID, string(raw))
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var candidates []model.CardCandidate
	for _, id := range ids {
		h, err := c.s.currentCard(ctx, c.tx, c.auth, c.space, id)
		if cardHidden(err) {
			continue
		}
		if err != nil {
			return err
		}
		visible, err := c.s.cardIdentityVisible(ctx, c.tx, c.auth, c.space, h)
		if err != nil {
			return err
		}
		if visible {
			candidates = append(candidates, model.CardCandidate{ID: id, Revision: h.Revision, Title: h.Title})
		}
	}
	for _, candidate := range candidates {
		if !slices.Contains(r.DistinctFrom, candidate.ID) {
			return &model.CardDuplicates{Candidates: candidates}
		}
	}
	for _, id := range r.DistinctFrom {
		if !slices.ContainsFunc(candidates, func(c model.CardCandidate) bool { return c.ID == id }) {
			return model.ErrInvalid
		}
	}
	return nil
}

func (c *wctx) writableCard(ctx context.Context, id string, expected int64) (cardRevision, error) {
	h, err := c.s.cardRevision(ctx, c.tx, c.auth, model.CardLookup{SpaceID: c.space, ID: id})
	if err != nil {
		return h, err
	}
	if err = c.s.authorize(ctx, c.auth, c.space, policy.MemoryWrite, id); err != nil {
		return h, err
	}
	if h.creator != c.auth.Principal && (!c.auth.Owner || h.body.Publication == "draft") {
		return h, model.ErrDenied
	}
	if h.mergedInto != "" || h.Revision != expected || h.body.Publication == "retired" {
		return h, model.ErrConflict
	}
	return h, nil
}

func (c *wctx) saveCard(ctx context.Context, m model.CardMutation, digest string) (model.CardReceipt, error) {
	var out model.CardReceipt
	var old cardRevision
	var err error
	if m.ID != "" {
		old, err = c.writableCard(ctx, m.ID, m.ExpectedRevision)
		if err != nil {
			return out, err
		}
	}
	h := model.CardHeader{ID: m.ID, Revision: m.ExpectedRevision + 1, Kind: m.Kind, Title: m.Title}
	var body model.CardBody[string]
	switch m.Action {
	case "merge":
		target, err := c.writableCard(ctx, m.TargetID, m.TargetExpectedRevision)
		if err != nil {
			return out, err
		}
		if old.Kind != target.Kind || old.body.Publication != "published" || target.body.Publication != "published" {
			return out, model.ErrConflict
		}
		body = mergeCardContents(target, old)
		h = target.CardHeader
		h.Revision++
		if _, err = c.tx.ExecContext(ctx, "UPDATE memory_cards SET merged_into=? WHERE id=? OR merged_into=?", h.ID, old.ID, old.ID); err != nil {
			return out, err
		}
		if _, err = c.tx.ExecContext(ctx, "DELETE FROM card_alias_keys WHERE card_id=?", old.ID); err != nil {
			return out, err
		}
	case "retire":
		h.Kind, h.Title = old.Kind, old.Title
		body = old.body
		body.Publication = "retired"
	case "edit":
		h.Kind = old.Kind
		h.Title, body, err = c.editCard(ctx, m, old)
		if err != nil {
			return out, err
		}
	default:
		if m.ID != "" && (old.Kind != m.Kind || old.body.Publication == "published" && m.Action == "draft") {
			return out, model.ErrConflict
		}
		body, err = c.cardBody(ctx, m)
		if err != nil {
			return out, err
		}
		firstPublish := m.Action == "publish" && old.body.Publication != "published"
		if firstPublish {
			if err = c.checkCardNames(ctx, m.CardWrite, cardAliasKeys(m.Title, m.Aliases)); err != nil {
				return out, err
			}
		} else if len(m.DistinctFrom) > 0 {
			return out, model.ErrInvalid
		}
	}
	out.Operation, out.Outcome = "card_write", "updated"
	switch m.Action {
	case "merge":
		out.Outcome = "merged"
	case "retire":
		out.Outcome = "retired"
	}
	if h.ID == "" {
		h.ID = app.NewID("card")
		out.Outcome = "created"
		_, err = c.tx.ExecContext(ctx, "INSERT INTO memory_cards(id,space_id,kind,creator,head) VALUES(?,?,?,?,?)", h.ID, c.space, h.Kind, c.auth.Principal, h.Revision)
	} else {
		_, err = c.tx.ExecContext(ctx, "UPDATE memory_cards SET head=? WHERE id=?", h.Revision, h.ID)
	}
	if err != nil {
		return out, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	decision, err := json.Marshal(m.Decision)
	if err != nil {
		return out, err
	}
	_, err = c.tx.ExecContext(ctx, `INSERT INTO card_revisions(card_id,revision,author,request_id,digest,title,publication,body,decision,recorded_at)
	VALUES(?,?,?,?,?,?,?,?,?,strftime('%Y-%m-%dT%H:%M:%fZ','now'))`, h.ID, h.Revision, c.auth.Principal, m.RequestID, digest, h.Title, body.Publication, string(raw), string(decision))
	if err != nil {
		return out, err
	}
	if _, err = c.tx.ExecContext(ctx, "DELETE FROM card_alias_keys WHERE card_id=?", h.ID); err != nil {
		return out, err
	}
	if body.Publication == "published" {
		for _, key := range cardAliasKeys(h.Title, body.Aliases) {
			if _, err = c.tx.ExecContext(ctx, "INSERT OR IGNORE INTO card_term_work SELECT ?,?,0,coalesce(max(rowid),0) FROM events", c.space, key); err != nil {
				return out, err
			}
			if _, err = c.tx.ExecContext(ctx, "INSERT INTO card_alias_keys(space_id,kind,name,card_id) VALUES(?,?,?,?)", c.space, h.Kind, key, h.ID); err != nil {
				return out, err
			}
		}
	}
	// Drop removed spellings, including their watermark: if reintroduced later
	// they must catch up on the period when imports did not index them.
	if _, err = c.tx.ExecContext(ctx, `DELETE FROM card_term_work WHERE space=? AND NOT EXISTS
 (SELECT 1 FROM card_alias_keys WHERE space_id=? AND name=term)`, c.space, c.space); err != nil {
		return out, err
	}
	out.Card = h
	return out, nil
}

func unionCardValues(dst, src []string) []string {
	for _, s := range src {
		if !slices.Contains(dst, s) {
			dst = append(dst, s)
		}
	}
	return dst
}

func mergeCardContents(target, old cardRevision) model.CardBody[string] {
	b := target.body
	b.Aliases = unionCardValues(b.Aliases, append([]string{old.Title}, old.body.Aliases...))
	b.Sources = unionCardValues(b.Sources, old.body.Sources)
	for _, l := range old.body.Lines {
		at := slices.IndexFunc(b.Lines, func(dst model.CardLine[string]) bool { return dst.Text == l.Text })
		if at < 0 {
			b.Lines = append(b.Lines, l)
		} else {
			b.Lines[at].Sources = unionCardValues(b.Lines[at].Sources, l.Sources)
		}
	}
	for _, l := range old.body.Links {
		at := slices.IndexFunc(b.Links, func(dst model.CardLink[string]) bool { return dst.Kind == l.Kind && dst.TargetID == l.TargetID })
		if at < 0 {
			b.Links = append(b.Links, l)
		} else {
			b.Links[at].Sources = unionCardValues(b.Links[at].Sources, l.Sources)
		}
	}
	b.Links = slices.DeleteFunc(b.Links, func(l model.CardLink[string]) bool { return l.TargetID == old.ID || l.TargetID == target.ID })
	return b
}

func (s *Store) WriteCard(ctx context.Context, a model.Auth, m model.CardMutation) (model.CardReceipt, error) {
	var out model.CardReceipt
	if !isNamedWriter(a) && !a.Owner {
		return out, model.ErrNamedAgent
	}
	if err := s.authorize(ctx, a, m.SpaceID, policy.MemoryWrite, m.ID); err != nil {
		return out, err
	}
	if err := m.CardWrite.Validate(); err != nil {
		return out, err
	}
	digest, err := schemeDigest("card_write_v1", m.CardWrite)
	if err != nil {
		return out, err
	}
	err = s.txn(ctx, "card.write", func(q querier) error {
		var previous string
		err := q.QueryRowContext(ctx, `SELECT v.digest,c.id,v.revision,c.kind,v.title FROM card_revisions v JOIN memory_cards c ON c.id=v.card_id
			WHERE v.author=? AND v.request_id=?`, a.Principal, m.RequestID).Scan(&previous, &out.Card.ID, &out.Card.Revision, &out.Card.Kind, &out.Card.Title)
		if err == nil {
			if previous != digest {
				return model.ErrRequestReused
			}
			if err := s.authorize(ctx, a, m.SpaceID, policy.MemoryWrite, out.Card.ID); err != nil {
				return err
			}
			out.Operation, out.Outcome = "card_write", "replayed"
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if m.ReplayOnly {
			return nil
		}
		if d := m.Decision; d != nil && (d.Conversation.SpaceID != m.SpaceID || d.Conversation.Provider != "aluna" || d.Conversation.Origin == "" || d.Conversation.ExternalID == "" || d.TurnID == "") {
			return model.ErrInvalid
		}
		c := wctx{s: s, tx: q, auth: a, space: m.SpaceID}
		out, err = c.saveCard(ctx, m, digest)
		return err
	})
	if err != nil {
		return model.CardReceipt{}, err
	}
	if out.Outcome == "created" || out.Outcome == "updated" || out.Outcome == "merged" {
		select {
		case s.cardWake <- struct{}{}:
		default:
		}
	}
	return out, nil
}
