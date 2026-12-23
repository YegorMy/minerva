package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type cardRevision struct {
	model.CardHeader
	creator    string
	mergedInto string
	body       model.CardBody[string]
}

// The explicit revision belongs to the requested ID; only head reads follow a merge.
func (s *Store) cardRevision(ctx context.Context, q querier, auth model.Auth, r model.CardLookup) (cardRevision, error) {
	var c cardRevision
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, r.ID); err != nil {
		return c, err
	}
	var raw []byte
	var headState string
	err := q.QueryRowContext(ctx, `SELECT c.id,v.revision,c.kind,v.title,c.creator,coalesce(c.merged_into,''),h.publication,v.body
	FROM memory_cards c JOIN card_revisions h ON h.card_id=c.id AND h.revision=c.head
	JOIN card_revisions v ON v.card_id=c.id AND v.revision=coalesce(nullif(?,0),c.head)
	WHERE c.id=? AND c.space_id=?`, r.Revision, r.ID, r.SpaceID).Scan(&c.ID, &c.Revision, &c.Kind, &c.Title, &c.creator, &c.mergedInto, &headState, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, model.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(raw, &c.body); err != nil {
		return c, err
	}
	if auth.Principal != c.creator {
		if c.body.Publication == "draft" || headState == "draft" || (!auth.Owner && (c.body.Publication != "published" || headState != "published")) {
			return c, model.ErrNotFound
		}
	}
	return c, nil
}

func (s *Store) currentCard(ctx context.Context, q querier, auth model.Auth, space, id string) (cardRevision, error) {
	r := model.CardLookup{SpaceID: space, ID: id}
	c, err := s.cardRevision(ctx, q, auth, r)
	if err == nil && c.mergedInto != "" {
		r.ID = c.mergedInto
		return s.cardRevision(ctx, q, auth, r)
	}
	return c, err
}

func verifiedCardBasis(src []model.CardEvidence) bool {
	for _, e := range src {
		if e.State == model.TaskSourceVerified && !e.Unavailable {
			return true
		}
	}
	return false
}

func (s *Store) cardBases(ctx context.Context, q querier, auth model.Auth, space string, ids []string) ([]model.CardEvidence, error) {
	out := make([]model.CardEvidence, 0, len(ids))
	// Aliases and merges can bring in the same pinned quotation via more than
	// one writer or turn. Count a source revision and byte range once.
	type coordinate struct {
		ref  model.SourceRef
		span model.SpanRef
	}
	seen := make(map[coordinate]bool)
	for i, id := range ids {
		e, err := s.readCardEvidence(ctx, q, auth, space, id)
		if err != nil {
			return nil, err
		}
		if e.State == model.TaskSourceVerified && e.TaskTransitionSource != nil && e.Ref != nil {
			key := coordinate{ref: *e.Ref}
			if e.Span != nil {
				key.span = *e.Span
			}
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		e.N = i + 1
		out = append(out, e)
	}
	return out, nil
}

func (s *Store) cardIdentityVisible(ctx context.Context, q querier, auth model.Auth, space string, c cardRevision) (bool, error) {
	if c.creator == auth.Principal || auth.Owner {
		return true, nil
	}
	bases, err := s.cardBases(ctx, q, auth, space, c.body.Sources)
	return verifiedCardBasis(bases), err
}

func cardHidden(err error) bool {
	return errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrDeleted) || errors.Is(err, model.ErrNotFound)
}

func (s *Store) cardLinkTarget(ctx context.Context, q querier, auth model.Auth, space, kind, id string) (string, string, error) {
	if kind == "context" {
		target, err := s.authorizedOwnerContext(ctx, q, auth, space, id, policy.MemoryHistory)
		return target, "context", err
	}
	c, err := s.currentCard(ctx, q, auth, space, id)
	if err != nil {
		return "", "", err
	}
	if c.body.Publication == "retired" {
		return "", "", model.ErrNotFound
	}
	ok, err := s.cardIdentityVisible(ctx, q, auth, space, c)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", model.ErrNotFound
	}
	return c.ID, c.Kind, nil
}

func (s *Store) ReadCard(ctx context.Context, auth model.Auth, r model.CardLookup) (model.CardReadResult, error) {
	var out model.CardReadResult
	if r.SpaceID == "" || r.ID == "" || r.Revision < 0 {
		return out, model.InvalidField("pass space_id and card id; omit revision for the current card or pass a positive revision")
	}
	err := s.snapshot(ctx, func(q querier) error {
		var c cardRevision
		var err error
		if r.Revision == 0 {
			c, err = s.currentCard(ctx, q, auth, r.SpaceID, r.ID)
		} else {
			c, err = s.cardRevision(ctx, q, auth, r)
		}
		if err != nil {
			return err
		}
		d := model.CardBody[model.CardEvidence]{Publication: c.body.Publication, Aliases: c.body.Aliases, Date: c.body.Date, EventStatus: c.body.EventStatus, Lines: []model.CardLine[model.CardEvidence]{}, Links: []model.CardLink[model.CardEvidence]{}}
		d.Sources, err = s.cardBases(ctx, q, auth, r.SpaceID, c.body.Sources)
		if err != nil {
			return err
		}
		own := auth.Owner || auth.Principal == c.creator
		if !own && !verifiedCardBasis(d.Sources) {
			return model.ErrNotFound
		}
		for i, l := range c.body.Lines {
			bases, err := s.cardBases(ctx, q, auth, r.SpaceID, l.Sources)
			if err != nil {
				return err
			}
			if own || verifiedCardBasis(bases) {
				d.Lines = append(d.Lines, model.CardLine[model.CardEvidence]{N: i + 1, Text: l.Text, Sources: bases})
			}
		}
		for i, l := range c.body.Links {
			bases, err := s.cardBases(ctx, q, auth, r.SpaceID, l.Sources)
			if err != nil {
				return err
			}
			if !own && !verifiedCardBasis(bases) {
				continue
			}
			id, _, err := s.cardLinkTarget(ctx, q, auth, r.SpaceID, l.Kind, l.TargetID)
			if cardHidden(err) {
				continue
			}
			if err != nil {
				return err
			}
			if id != c.ID {
				d.Links = append(d.Links, model.CardLink[model.CardEvidence]{N: i + 1, Kind: l.Kind, TargetID: id, Sources: bases})
			}
		}
		out = model.CardReadResult{Operation: "card_read", Card: c.CardHeader, Detail: d}
		return nil
	})
	return out, err
}

func (s *ReadStore) ReadCard(ctx context.Context, a model.Auth, r model.CardLookup) (model.CardReadResult, error) {
	return s.st.ReadCard(ctx, a, r)
}
