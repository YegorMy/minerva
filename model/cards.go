package model

import (
	"strings"
	"time"
)

type CardBasis struct {
	TaskSourceChoice
	Reason string `json:"reason,omitempty"`
}

type CardLine[S any] struct {
	Text    string `json:"text"`
	Sources []S    `json:"sources"`
}

type CardLink[S any] struct {
	Kind     string `json:"kind"`
	TargetID string `json:"target_id"`
	Sources  []S    `json:"sources"`
}

// CardWrite replaces the contents of one revision. Turn addresses come from the host.
type CardWrite struct {
	SpaceID                string                `json:"space_id"`
	SessionID              string                `json:"session_id"`
	RequestID              string                `json:"request_id"`
	Action                 string                `json:"action"`
	ID                     string                `json:"id,omitempty"`
	ExpectedRevision       int64                 `json:"expected_revision,omitempty"`
	TargetID               string                `json:"target_id,omitempty"`
	TargetExpectedRevision int64                 `json:"target_expected_revision,omitempty"`
	DistinctFrom           []string              `json:"distinct_from,omitempty"`
	Kind                   string                `json:"kind,omitempty"`
	Title                  string                `json:"title,omitempty"`
	Aliases                []string              `json:"aliases,omitempty"`
	Sources                []CardBasis           `json:"sources,omitempty"`
	Lines                  []CardLine[CardBasis] `json:"lines,omitempty"`
	Links                  []CardLink[CardBasis] `json:"links,omitempty"`
	Date                   *CardDate             `json:"date,omitempty"`
	EventStatus            string                `json:"event_status,omitempty"`
}

type CardMutation struct {
	ReplayOnly bool `json:"-"`
	CardWrite
	Decision     *TaskDecisionLocation `json:"decision,omitempty"`
	OwnerEventID string                `json:"owner_event_id,omitempty"`
}

type CardLookup struct {
	SpaceID  string `json:"space_id"`
	ID       string `json:"id"`
	Revision int64  `json:"revision,omitempty"`
}

type CardHeader struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
}

type CardReceipt struct {
	Operation string     `json:"operation"`
	Outcome   string     `json:"outcome"`
	Card      CardHeader `json:"card"`
}

type CardBody[S any] struct {
	Publication string        `json:"publication"`
	Aliases     []string      `json:"aliases"`
	Sources     []S           `json:"sources"`
	Lines       []CardLine[S] `json:"lines"`
	Links       []CardLink[S] `json:"links"`
	Date        *CardDate     `json:"date,omitempty"`
	EventStatus string        `json:"event_status,omitempty"`
}

type CardEvidence struct {
	*TaskTransitionSource
	State       TaskSourceState `json:"state,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Unavailable bool            `json:"unavailable,omitempty"`
}

type CardReadResult struct {
	Operation string                 `json:"operation"`
	Card      CardHeader             `json:"card"`
	Detail    CardBody[CardEvidence] `json:"detail"`
}

func cardText(s string, max int) bool {
	return requiredNoteField(s, max) && !strings.ContainsAny(s, "\r\n")
}

func validCardBases(bases []CardBasis, required bool) bool {
	if (required && len(bases) == 0) || len(bases) > MaxEvidenceRefs {
		return false
	}
	for _, b := range bases {
		if b.TaskSourceChoice.Validate() != nil {
			return false
		}
		if b.Kind == TaskSourceOwnerTurn && strings.TrimSpace(b.Quote) == "" {
			return false
		}
		if (b.Kind == TaskSourceAssistantTurn) != (b.Reason != "") {
			return false
		}
		if b.Reason != "" && !requiredNoteField(b.Reason, MaxStatementBytes) {
			return false
		}
	}
	return true
}

func (d CardDate) valid() bool {
	from, err := time.Parse(time.DateOnly, d.From)
	to, err2 := time.Parse(time.DateOnly, d.To)
	if err != nil || err2 != nil || to.Before(from) {
		return false
	}
	switch d.Precision {
	case "day":
		return true
	case "month":
		return from.Day() == 1 && to.Equal(from.AddDate(0, 1, -1))
	case "approx":
		return true
	}
	return false
}

func (r CardWrite) Validate() error {
	if r.SpaceID == "" || !requiredNoteField(r.RequestID, MaxRequestIDBytes) || !requiredNoteField(r.SessionID, 256) || r.ExpectedRevision < 0 || (r.ID == "") != (r.ExpectedRevision == 0) {
		return &taskRule{ErrInvalid, "supply space_id, session_id and request_id (session_id and request_id require visible text within 256 UTF-8 bytes without control characters); supply id with a positive expected_revision only for an existing card"}
	}
	if r.Action == "retire" || r.Action == "merge" {
		if r.ID == "" || r.Kind != "" || r.Title != "" || len(r.Aliases)+len(r.Sources)+len(r.Lines)+len(r.Links)+len(r.DistinctFrom) > 0 || r.Date != nil || r.EventStatus != "" {
			return &taskRule{ErrInvalid, "retire and merge require id and expected_revision; omit the card contents and distinct_from"}
		}
		if r.Action == "merge" && (r.TargetID == "" || r.TargetID == r.ID || r.TargetExpectedRevision <= 0) {
			return &taskRule{ErrInvalid, "merge requires a different target_id and a positive target_expected_revision"}
		}
		if r.Action == "retire" && (r.TargetID != "" || r.TargetExpectedRevision != 0) {
			return &taskRule{ErrInvalid, "omit target_id and target_expected_revision on retire"}
		}
		return nil
	}
	if r.Action != "publish" && r.Action != "draft" || r.TargetID != "" || r.TargetExpectedRevision != 0 || !cardText(r.Title, 256) || r.Kind != "person" && r.Kind != "event" {
		return &taskRule{ErrInvalid, "use draft or publish with kind person or event, a nonblank single-line title within 256 UTF-8 bytes, and no merge target"}
	}
	if r.Kind == "event" {
		if r.Date == nil || !r.Date.valid() || (r.EventStatus != "planned" && r.EventStatus != "happened" && r.EventStatus != "cancelled") {
			return &taskRule{ErrInvalid, "events require a valid date interval and event_status planned, happened or cancelled"}
		}
	} else if r.Date != nil || r.EventStatus != "" {
		return &taskRule{ErrInvalid, "date and event_status apply only to event cards"}
	}
	if !validCardBases(r.Sources, r.Action == "publish") {
		return &taskRule{ErrInvalid, "use up to 64 valid sources; publish requires at least one. Use an exact quote for owner_turn or a reason for assistant_turn"}
	}
	for _, a := range r.Aliases {
		if !cardText(a, 256) {
			return &taskRule{ErrInvalid, "each alias needs nonblank single-line text within 256 UTF-8 bytes"}
		}
	}
	for _, l := range r.Lines {
		if !cardText(l.Text, MaxStatementBytes) || !validCardBases(l.Sources, true) {
			return &taskRule{ErrInvalid, "each line needs nonblank single-line text within 65536 UTF-8 bytes and at least one valid source"}
		}
	}
	for _, l := range r.Links {
		if l.TargetID == "" || !validCardBases(l.Sources, true) {
			return &taskRule{ErrInvalid, "each link requires a target_id and at least one valid source"}
		}
		switch l.Kind {
		case "participant", "relative", "colleague", "context":
		default:
			return &taskRule{ErrInvalid, "link kind must be participant, relative, colleague or context"}
		}
	}
	return nil
}

// CardDuplicates carries only accessible, current publication headers.
type CardCandidate struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Title    string `json:"title"`
}
type CardDuplicates struct {
	Candidates []CardCandidate `json:"candidates"`
}

func (*CardDuplicates) Error() string { return "card name conflict" }
func (*CardDuplicates) Unwrap() error { return ErrConflict }
