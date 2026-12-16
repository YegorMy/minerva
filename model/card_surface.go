package model

import "unicode/utf8"

// SurfaceCardsRequest asks for card headers before an owner's conversation turn.
// Cards surface only by a direct name in Text. A named person may add events
// linked to them inside ContextIDs (or the legacy Context name). Exclude hides
// cards already in the window. Seeds are accepted for compatibility and ignored.
type SurfaceCardsRequest struct {
	SpaceID        string   `json:"space_id"`
	ConversationID string   `json:"conversation_id"`
	Text           string   `json:"text"`
	ContextIDs     []string `json:"context_ids,omitempty"`
	Context        string   `json:"context,omitempty"`
	Seeds          []string `json:"seeds,omitempty"`
	Exclude        []string `json:"exclude,omitempty"`
	MaxItems       int      `json:"max_items,omitempty"`
	MaxBytes       int      `json:"max_bytes,omitempty"`
}

func (r SurfaceCardsRequest) Validate() error {
	if r.Context != "" && r.ContextIDs != nil {
		return InvalidField("choose context_ids or the legacy context name")
	}
	if r.SpaceID == "" || r.ConversationID == "" || len(r.Text) > 4096 || !utf8.ValidString(r.Text) ||
		len(r.Seeds) > 10 || len(r.Exclude) > 100 || r.MaxItems < 0 || r.MaxBytes < 0 {
		return ErrInvalid
	}
	return nil
}

type SurfaceCardsResult struct {
	Cards []SurfaceCard `json:"cards"`
}

type SurfaceCard struct {
	ID          string        `json:"id"`
	Revision    int64         `json:"revision"`
	Kind        string        `json:"kind"`
	Title       string        `json:"title"`
	State       string        `json:"state"`
	Date        *CardDate     `json:"date,omitempty"`
	EventStatus string        `json:"event_status,omitempty"`
	Weight      float64       `json:"weight"`
	Why         SurfaceReason `json:"why"`
}

// CardDate is an inclusive interval of calendar dates in YYYY-MM-DD form.
type CardDate struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Precision string `json:"precision"`
}

type SurfaceReason struct {
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	Form      string `json:"form,omitempty"`
	Ambiguous bool   `json:"ambiguous,omitempty"`
	Via       string `json:"via,omitempty"`
	ViaTitle  string `json:"via_title,omitempty"`
}
