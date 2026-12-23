package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"

	"github.com/YegorMy/minerva/model"
)

// Clients carry a path unchanged. Keeping the endpoints inside its opaque ID
// lets an old receipt resolve through a later merge in either direction.
type cardPath struct{ Space, Kind, From, To string }

func aliasCardPath(space, name, card string) cardPath {
	digest := sha256.Sum256([]byte(name))
	return cardPath{space, "alias", base64.RawURLEncoding.EncodeToString(digest[:]), card}
}
func (p cardPath) id() string {
	b, _ := json.Marshal([4]string{p.Space, p.Kind, p.From, p.To})
	return "p1_" + base64.RawURLEncoding.EncodeToString(b)
}
func unpackCardPath(id string) (cardPath, bool) {
	if len(id) < 4 || len(id) > 4096 || id[:3] != "p1_" {
		return cardPath{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(id[3:])
	var a []string
	if err != nil || json.Unmarshal(b, &a) != nil || len(a) != 4 {
		return cardPath{}, false
	}
	p := cardPath{a[0], a[1], a[2], a[3]}
	return p, p.Space != "" && p.From != "" && p.To != "" && (p.Kind == "alias" || p.Kind == "link" || p.Kind == "context")
}
func indexCardJournal(ctx context.Context, q querier, space string, e model.Event) error {
	if !(e.Role == "memory" && e.Kind == "surface") && !(e.Role == "tool" && e.Kind == "result") {
		return nil
	}
	var j struct {
		Turn string `json:"turn_id"`
		Data struct {
			Status string
			Cards  []struct {
				ID, Path, Why, Via string
				Revision           int64
			}
			Card struct {
				Operation string
				ID        string `json:"card_id"`
				Revision  int64
			}
		}
	}
	if json.Unmarshal(e.Raw, &j) != nil || j.Turn == "" {
		return nil
	}
	add := func(card, path string) error {
		_, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO card_journal_signals VALUES(?,?,?,?,?,?,?,?)`, e.ID, space, e.ConversationID, j.Turn, e.Ordinal, card, path, eventStamp(e))
		return err
	}
	if e.Role == "tool" {
		c := j.Data.Card
		if j.Data.Status == "completed" && c.Operation == "card_read" && c.ID != "" && c.Revision > 0 {
			return add(c.ID, "")
		}
		return nil
	}
	if j.Data.Status != "ok" {
		return nil
	}
	for _, c := range j.Data.Cards {
		p, ok := unpackCardPath(c.Path)
		if ok && c.Revision > 0 && p.Space == space && p.Kind == c.Why && p.To == c.ID && (p.Kind != "link" || p.From == c.Via) {
			if err := add(c.ID, c.Path); err != nil {
				return err
			}
		}
	}
	return nil
}
