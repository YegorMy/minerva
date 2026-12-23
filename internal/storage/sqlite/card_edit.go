package sqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"

	"github.com/YegorMy/minerva/model"
)

// editCard applies action=edit to the stored revision. What the request does not
// name is carried over as stored, including hidden links and repeated sources.
func (c *wctx) editCard(ctx context.Context, m model.CardMutation, old cardRevision) (string, model.CardBody[string], error) {
	title, b := old.Title, old.body
	before, err := json.Marshal(old.body)
	if err != nil {
		return "", b, err
	}
	if old.Kind != "event" && (m.Date != nil || m.EventStatus != "") {
		return "", b, model.InvalidField("date and event_status apply only to event cards")
	}

	claim := false // the card claims its title, date and event status
	if m.Title != "" && m.Title != title {
		title, claim = m.Title, true
	}
	if m.Date != nil && (b.Date == nil || *m.Date != *b.Date) {
		b.Date, claim = m.Date, true
	}
	if m.EventStatus != "" && m.EventStatus != b.EventStatus {
		b.EventStatus, claim = m.EventStatus, true
	}
	var root model.CardPath
	added, err := c.bindBases(ctx, m, root.Field("sources"), m.Sources)
	if err != nil {
		return "", b, err
	}
	b.Sources, err = editedBases(root.Field("keep_sources"), old.body.Sources, m.KeepSources, claim, added)
	if err != nil {
		return "", b, err
	}
	if len(b.Sources) == 0 && b.Publication == "published" {
		return "", b, root.Field("sources").Refuse(model.ErrInvalid, "a published card would have no source; name keep_sources or sources")
	}

	b.Aliases = slices.Clone(b.Aliases)
	for i, alias := range m.AliasesRemove {
		if !slices.Contains(old.body.Aliases, alias) {
			return "", b, root.Field("aliases_remove").At(i).Refuse(model.ErrInvalid, "the card has no such alias")
		}
		b.Aliases = slices.DeleteFunc(b.Aliases, func(a string) bool { return a == alias })
	}
	b.Aliases = unionCardValues(b.Aliases, m.AliasesAdd)

	b.Lines, err = editRows("lines", old.body.Lines, m.Changes, func(at model.CardPath, ch model.CardChange, line model.CardLine[string]) (model.CardLine[string], error) {
		changed := ch.Text != "" && ch.Text != line.Text
		if changed {
			line.Text = ch.Text
		}
		added, err := c.bindBases(ctx, m, at.Field("sources"), ch.Sources)
		if err != nil {
			return line, err
		}
		line.Sources, err = editedBases(at.Field("keep_sources"), line.Sources, ch.KeepSources, changed, added)
		if err == nil && len(line.Sources) == 0 {
			err = at.Field("sources").Refuse(model.ErrInvalid, "the line would have no source; name keep_sources or sources")
		}
		return line, err
	})
	if err != nil {
		return "", b, err
	}
	b.Links, err = editRows("links", old.body.Links, m.Changes, func(at model.CardPath, ch model.CardChange, link model.CardLink[string]) (model.CardLink[string], error) {
		// A carried link keeps its stored target unchecked.
		if ch.Op == "add" {
			id, err := c.newCardLink(ctx, m.ID, old.Kind, ch.Kind, ch.TargetID)
			if err != nil {
				return link, err
			}
			link.Kind, link.TargetID = ch.Kind, id
		}
		added, err := c.bindBases(ctx, m, at.Field("sources"), ch.Sources)
		if err != nil {
			return link, err
		}
		link.Sources, err = editedBases(at.Field("keep_sources"), link.Sources, ch.KeepSources, false, added)
		if err == nil && len(link.Sources) == 0 {
			err = at.Field("sources").Refuse(model.ErrInvalid, "the link would have no source; name keep_sources or sources")
		}
		return link, err
	})
	if err != nil {
		return "", b, err
	}

	after, err := json.Marshal(b)
	if err == nil && title == old.Title && bytes.Equal(before, after) {
		err = model.InvalidField("this edit changes nothing in the card")
	}
	return title, b, err
}

// editedBases is the one source rule for a card, a line and a link. An unchanged
// claim keeps its stored sources unless keep_sources narrows them; a changed one
// stands only on keep_sources and the added sources.
func editedBases(keepAt model.CardPath, stored []string, keep []int, changed bool, added []string) ([]string, error) {
	out := stored
	if changed || keep != nil {
		out = []string{}
		for i, n := range keep {
			if n < 1 || n > len(stored) {
				return nil, keepAt.At(i).Refuse(model.ErrInvalid, "the stored revision has no source with this number")
			}
			out = unionCardValues(out, stored[n-1:n])
		}
	}
	return unionCardValues(out, added), nil
}

// editRows applies the operations on one list. Their numbers count in the stored
// rows; an inserted or moved row lands in front of the row that Before names.
func editRows[R any](list string, stored []R, changes []model.CardChange, edit func(model.CardPath, model.CardChange, R) (R, error)) ([]R, error) {
	front := make([][]R, len(stored)+1) // front[len(stored)] is the end
	stays := make([][]R, len(stored))
	for i, row := range stored {
		stays[i] = []R{row}
	}
	for i, ch := range changes {
		if ch.List != list {
			continue
		}
		var root model.CardPath
		at := root.Field("changes").At(i)
		var row R
		if ch.Op != "add" {
			if ch.N > len(stored) {
				return nil, at.Field("n").Refuse(model.ErrInvalid, "the stored revision has no row with this number")
			}
			row, stays[ch.N-1] = stored[ch.N-1], nil
		}
		if ch.Op == "remove" {
			continue
		}
		place := len(stored) + 1
		if ch.Before != nil {
			if place = *ch.Before; place < 1 || place > len(stored)+1 {
				return nil, at.Field("before").Refuse(model.ErrInvalid, "before runs from 1 to the number of stored rows plus 1")
			}
		}
		row, err := edit(at, ch, row)
		if err != nil {
			return nil, err
		}
		if ch.Op == "add" || ch.Before != nil {
			front[place-1] = append(front[place-1], row)
		} else {
			stays[ch.N-1] = []R{row}
		}
	}
	out := []R{}
	for i := range stored {
		out = append(append(out, front[i]...), stays[i]...)
	}
	return append(out, front[len(stored)]...), nil
}
