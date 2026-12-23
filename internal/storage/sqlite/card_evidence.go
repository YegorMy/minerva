package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/model"
)

// A rolling fingerprint selects possible offsets in one pass, even for long
// pasted messages. SHA-256 then verifies the exact bytes before pinning a span.
const cardQuotePrime uint32 = 16777619

func cardFingerprint(text string) uint32 {
	var h uint32
	for i := 0; i < len(text); i++ {
		h = h*cardQuotePrime + uint32(text[i])
	}
	return h
}
func cardQuoteDigest(text string) []byte {
	h := sha256.Sum256([]byte(text))
	return append(binary.BigEndian.AppendUint32(nil, cardFingerprint(text)), h[:]...)
}

// Only the hash and byte length of an unresolved quotation survive the write.
// Upon import we pin its byte coordinates in the original source revision.
func pendingCardSpan(ctx context.Context, q querier, ref model.SourceRef, n int, want []byte) (*model.SpanRef, error) {
	var raw []byte
	if err := q.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", ref.EventID, ref.Revision).Scan(&raw); err != nil {
		return nil, err
	}
	var event model.Event
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, err
	}
	if n <= 0 || len(want) != 4+sha256.Size {
		return nil, model.ErrInvalid
	}
	fingerprint := binary.BigEndian.Uint32(want)
	power := uint32(1)
	for i := 1; i < n; i++ {
		power *= cardQuotePrime
	}
	for i, p := range event.Parts {
		if p.Kind != "text" || len(p.Text) < n {
			continue
		}
		h := cardFingerprint(p.Text[:n])
		for start := 0; ; start++ {
			if h == fingerprint {
				sum := sha256.Sum256([]byte(p.Text[start : start+n]))
				if bytes.Equal(sum[:], want[4:]) {
					return &model.SpanRef{EventID: ref.EventID, Revision: ref.Revision, PartIndex: i, Start: start, End: start + n}, nil
				}
			}
			if start+n == len(p.Text) {
				break
			}
			h = (h-uint32(p.Text[start])*power)*cardQuotePrime + uint32(p.Text[start+n])
		}
	}
	return nil, nil
}

func (c *wctx) cardEvidence(ctx context.Context, m model.CardMutation, b model.CardBasis) (string, error) {
	t := model.TaskTransitionWrite{Source: b.TaskSourceChoice, Decision: m.Decision}
	if b.Kind != model.TaskSourceRef {
		if m.Decision == nil {
			return "", model.ErrTaskTurnUnavailable
		}
		t.Journal = &model.TaskJournalSource{Conversation: m.Decision.Conversation, TurnID: m.Decision.TurnID}
		if b.Kind == model.TaskSourceOwnerTurn {
			if m.OwnerEventID == "" {
				return "", model.ErrTaskOwnerMessageAbsent
			}
			t.Journal.EventExternalID = m.OwnerEventID
		}
	}
	source, conv, state, err := c.prepareTaskSource(ctx, &t, c.auth.Principal)
	if err != nil {
		return "", err
	}
	// A ref is immutable, and repeated claims about the same turn share a binding.
	key := struct {
		Space, Author string
		Basis         model.CardBasis
		Journal       *model.TaskJournalSource
	}{c.space, c.auth.Principal, b, t.Journal}
	id, err := schemeDigest("card_evidence_v1", key)
	if err != nil {
		return "", err
	}
	var n int
	var digest []byte
	if state == model.TaskSourcePending && b.Quote != "" {
		n = len(b.Quote)
		digest = cardQuoteDigest(b.Quote)
	}
	source.Quote = ""
	raw, err := json.Marshal(source)
	if err != nil {
		return "", err
	}
	_, err = c.tx.ExecContext(ctx, `INSERT INTO card_evidence(id,space_id,author,conversation_id,state,source,reason,quote_length,quote_hash)
	VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, id, c.space, c.auth.Principal, conv, state, string(raw), b.Reason, n, digest)
	return id, err
}

func reconcileCardSources(ctx context.Context, q querier, conversations map[string]struct{}) error {
	for conv := range conversations {
		rows, err := q.QueryContext(ctx, `SELECT id,author,source,quote_length,quote_hash FROM card_evidence WHERE conversation_id=? AND state='pending'`, conv)
		if err != nil {
			return err
		}
		type pending struct {
			id, author string
			raw, hash  []byte
			n          int
		}
		var items []pending
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.id, &p.author, &p.raw, &p.n, &p.hash); err != nil {
				rows.Close()
				return err
			}
			items = append(items, p)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, p := range items {
			var src model.TaskTransitionSource
			if err := json.Unmarshal(p.raw, &src); err != nil {
				return err
			}
			state, err := resolveTaskJournalSource(ctx, q, &src, p.author)
			if err != nil {
				return err
			}
			if state == model.TaskSourcePending {
				continue
			}
			if state == model.TaskSourceVerified && p.n > 0 {
				src.Span, err = pendingCardSpan(ctx, q, *src.Ref, p.n, p.hash)
				if err != nil {
					return err
				}
				if src.Span == nil {
					state = model.TaskSourceUnconfirmed
					src.Ref = nil
				}
			}
			raw, err := json.Marshal(src)
			if err != nil {
				return err
			}
			if _, err = q.ExecContext(ctx, "UPDATE card_evidence SET source=?,state=?,quote_length=0,quote_hash=NULL WHERE id=?", string(raw), state, p.id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) readCardEvidence(ctx context.Context, q querier, auth model.Auth, space, id string) (model.CardEvidence, error) {
	var raw []byte
	var t model.TaskTransition
	var reason string
	err := q.QueryRowContext(ctx, "SELECT source,state,conversation_id,reason FROM card_evidence WHERE space_id=? AND id=?", space, id).Scan(&raw, &t.SourceState, &t.SourceConversationID, &reason)
	if err != nil {
		return model.CardEvidence{}, err
	}
	if err = json.Unmarshal(raw, &t.Source); err != nil {
		return model.CardEvidence{}, err
	}
	if err = s.redactTaskTransition(ctx, q, auth, space, &t); err != nil {
		return model.CardEvidence{}, err
	}
	if t.Source == nil {
		return model.CardEvidence{Unavailable: true}, nil
	}
	if t.Source.Span != nil {
		cite, err := s.projectQuote(ctx, q, auth, space, *t.Source.Span)
		if errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrDeleted) || errors.Is(err, model.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			return model.CardEvidence{Unavailable: true}, nil
		}
		if err != nil {
			return model.CardEvidence{}, err
		}
		t.Source.Quote = cite.Quote
	}
	return model.CardEvidence{TaskTransitionSource: t.Source, Reason: reason, State: t.SourceState}, nil
}
