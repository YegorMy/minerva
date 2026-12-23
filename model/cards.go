package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type CardBasis struct {
	TaskSourceChoice
	Reason string `json:"reason,omitempty"`
}

// CardLine.N and CardLink.N are set by card reads only: the row's position in the
// stored revision, from one. Requests and stored bodies leave them empty.
type CardLine[S any] struct {
	N       int    `json:"n,omitempty"`
	Text    string `json:"text"`
	Sources []S    `json:"sources"`
}

type CardLink[S any] struct {
	N        int    `json:"n,omitempty"`
	Kind     string `json:"kind"`
	TargetID string `json:"target_id"`
	Sources  []S    `json:"sources"`
}

// CardWrite makes one revision. Publish and draft carry the whole card; edit
// carries only what changes. Turn addresses come from the host.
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
	// The fields below belong to edit. Left empty they stay out of the request
	// digest, so receipts of earlier publish and draft requests still replay.
	KeepSources   []int        `json:"keep_sources,omitzero"` // [] keeps no stored source
	AliasesAdd    []string     `json:"aliases_add,omitempty"`
	AliasesRemove []string     `json:"aliases_remove,omitempty"`
	Changes       []CardChange `json:"changes,omitempty"`
}

// CardChange is one edit operation on a line or a link. N, Before and KeepSources
// count in the stored revision named by expected_revision.
type CardChange struct {
	Op          string      `json:"op"`
	List        string      `json:"list"`
	N           int         `json:"n,omitempty"`
	Before      *int        `json:"before,omitempty"`
	Text        string      `json:"text,omitempty"`
	Kind        string      `json:"kind,omitempty"`
	TargetID    string      `json:"target_id,omitempty"`
	KeepSources []int       `json:"keep_sources,omitzero"`
	Sources     []CardBasis `json:"sources,omitempty"`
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
	N int `json:"n,omitempty"` // position in the stored source list, from one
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

// CardPath is a place in a card_write request, such as changes[1].sources[0].
// Only fixed field names and indexes build one, so no request text reaches it.
type CardPath struct{ path string }

func (p CardPath) Field(name fieldRuleText) CardPath {
	if p.path == "" {
		return CardPath{string(name)}
	}
	return CardPath{p.path + "." + string(name)}
}

func (p CardPath) At(i int) CardPath { return CardPath{fmt.Sprintf("%s[%d]", p.path, i)} }

// Refuse puts the path in front of a refusal and keeps its kind. A fixed rule
// keeps its own words; reason describes a failure that carries none.
func (p CardPath) Refuse(err error, reason fieldRuleText) error {
	var e *taskRule
	if errors.As(err, &e) {
		return &taskRule{e.kind, p.path + ": " + e.rule}
	}
	return &taskRule{err, p.path + ": " + string(reason)}
}

func (b CardBasis) check() error {
	if s := b.Span; b.Kind == TaskSourceRef && s != nil {
		if b.Quote == "" {
			return InvalidField("a span needs its exact quote; update a card with action=edit, which keeps its sources without quotes, or read the quotes with card_read quotes=true (a full publish or draft requires exact quotes)")
		}
		if b.Ref != nil && s.ValidateShape() == nil && s.EventID == b.Ref.EventID && s.Revision == b.Ref.Revision && len(b.Quote) != s.End-s.Start {
			return InvalidField(fieldRuleText(fmt.Sprintf("the quote is %d bytes, its span covers %d", len(b.Quote), s.End-s.Start)))
		}
	}
	if err := b.TaskSourceChoice.Validate(); err != nil {
		return err
	}
	switch {
	case b.Kind == TaskSourceOwnerTurn && strings.TrimSpace(b.Quote) == "":
		return InvalidField("owner_turn needs an exact quote")
	case b.Kind == TaskSourceAssistantTurn && b.Reason == "":
		return InvalidField("assistant_turn needs a reason")
	case b.Kind != TaskSourceAssistantTurn && b.Reason != "":
		return InvalidField("reason applies only to assistant_turn")
	case b.Reason != "" && !requiredNoteField(b.Reason, MaxStatementBytes):
		return InvalidField("reason needs visible text within 65536 UTF-8 bytes without control characters")
	}
	return nil
}

func checkCardBases(at CardPath, bases []CardBasis, required bool) error {
	if required && len(bases) == 0 {
		return at.Refuse(ErrInvalid, "at least one source is required")
	}
	if len(bases) > MaxEvidenceRefs {
		return at.Refuse(ErrInvalid, "use up to 64 sources")
	}
	for i, b := range bases {
		if err := b.check(); err != nil {
			return at.At(i).Refuse(err, "")
		}
	}
	return nil
}

func validCardEventStatus(s string) bool {
	return s == "planned" || s == "happened" || s == "cancelled"
}

func checkCardLinkKind(at CardPath, kind string) error {
	switch kind {
	case "participant", "relative", "colleague", "context":
		return nil
	}
	return at.Refuse(ErrInvalid, "link kind must be participant, relative, colleague or context")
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
	if r.Action != "edit" && (r.KeepSources != nil || len(r.AliasesAdd)+len(r.AliasesRemove)+len(r.Changes) > 0) {
		return &taskRule{ErrInvalid, "keep_sources, aliases_add, aliases_remove and changes apply only to action=edit"}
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
	if r.Action == "edit" {
		return r.validateEdit()
	}
	if r.Action != "publish" && r.Action != "draft" || r.TargetID != "" || r.TargetExpectedRevision != 0 || !cardText(r.Title, 256) || r.Kind != "person" && r.Kind != "event" {
		return &taskRule{ErrInvalid, "use draft or publish with kind person or event, a nonblank single-line title within 256 UTF-8 bytes, and no merge target"}
	}
	if r.Kind == "event" {
		if r.Date == nil || !r.Date.valid() || !validCardEventStatus(r.EventStatus) {
			return &taskRule{ErrInvalid, "events require a valid date interval and event_status planned, happened or cancelled"}
		}
	} else if r.Date != nil || r.EventStatus != "" {
		return &taskRule{ErrInvalid, "date and event_status apply only to event cards"}
	}
	var root CardPath
	if err := checkCardBases(root.Field("sources"), r.Sources, r.Action == "publish"); err != nil {
		return err
	}
	for _, a := range r.Aliases {
		if !cardText(a, 256) {
			return &taskRule{ErrInvalid, "each alias needs nonblank single-line text within 256 UTF-8 bytes"}
		}
	}
	for i, l := range r.Lines {
		at := root.Field("lines").At(i)
		if !cardText(l.Text, MaxStatementBytes) {
			return at.Refuse(ErrInvalid, "each line needs nonblank single-line text within 65536 UTF-8 bytes")
		}
		if err := checkCardBases(at.Field("sources"), l.Sources, true); err != nil {
			return err
		}
	}
	for i, l := range r.Links {
		at := root.Field("links").At(i)
		if l.TargetID == "" {
			return at.Refuse(ErrInvalid, "each link requires a target_id")
		}
		if err := checkCardLinkKind(at, l.Kind); err != nil {
			return err
		}
		if err := checkCardBases(at.Field("sources"), l.Sources, true); err != nil {
			return err
		}
	}
	return nil
}

// validateEdit checks what needs no stored revision.
func (r CardWrite) validateEdit() error {
	if r.ID == "" || r.Kind != "" || r.TargetID != "" || r.TargetExpectedRevision != 0 || len(r.Aliases)+len(r.Lines)+len(r.Links)+len(r.DistinctFrom) > 0 {
		return &taskRule{ErrInvalid, "edit requires id and expected_revision; omit kind, lines, links, aliases, distinct_from, target_id and target_expected_revision"}
	}
	if r.Title != "" && !cardText(r.Title, 256) {
		return &taskRule{ErrInvalid, "title needs nonblank single-line text within 256 UTF-8 bytes"}
	}
	if r.Date != nil && !r.Date.valid() || r.EventStatus != "" && !validCardEventStatus(r.EventStatus) {
		return &taskRule{ErrInvalid, "events require a valid date interval and event_status planned, happened or cancelled"}
	}
	var root CardPath
	if err := checkCardBases(root.Field("sources"), r.Sources, false); err != nil {
		return err
	}
	for i, a := range r.AliasesAdd {
		if !cardText(a, 256) {
			return root.Field("aliases_add").At(i).Refuse(ErrInvalid, "each alias needs nonblank single-line text within 256 UTF-8 bytes")
		}
	}
	type row struct {
		list string
		n    int
	}
	named := map[row]bool{}
	for i, ch := range r.Changes {
		at := root.Field("changes").At(i)
		if err := ch.check(at); err != nil {
			return err
		}
		if key := (row{ch.List, ch.N}); ch.N > 0 {
			if named[key] {
				return at.Field("n").Refuse(ErrInvalid, "another change already names this row")
			}
			named[key] = true
		}
	}
	return nil
}

func (ch CardChange) check(at CardPath) error {
	line := ch.List == "lines"
	if !line && ch.List != "links" {
		return at.Field("list").Refuse(ErrInvalid, "list must be lines or links")
	}
	var fits bool
	var shape fieldRuleText
	switch ch.Op {
	case "add":
		fits = ch.N == 0 && ch.KeepSources == nil && (line && ch.Kind == "" && ch.TargetID == "" || !line && ch.Text == "" && ch.Before == nil)
		shape = "add takes text, sources and optionally before for a line, or kind, target_id and sources for a link"
	case "change":
		fits = ch.N > 0 && ch.Kind == "" && ch.TargetID == "" && (line || ch.Text == "" && ch.Before == nil)
		shape = "change takes n; a line also takes text, before, keep_sources and sources, a link only keep_sources and sources"
	case "remove":
		fits = ch.N > 0 && ch.Text == "" && ch.Kind == "" && ch.TargetID == "" && ch.Before == nil && ch.KeepSources == nil && len(ch.Sources) == 0
		shape = "remove takes only n"
	default:
		return at.Field("op").Refuse(ErrInvalid, "op must be add, change or remove")
	}
	if !fits {
		return at.Refuse(ErrInvalid, shape)
	}
	if line && (ch.Op == "add" || ch.Text != "") && !cardText(ch.Text, MaxStatementBytes) {
		return at.Field("text").Refuse(ErrInvalid, "a line needs nonblank single-line text within 65536 UTF-8 bytes")
	}
	if !line && ch.Op == "add" {
		if ch.TargetID == "" {
			return at.Field("target_id").Refuse(ErrInvalid, "a link requires a target_id")
		}
		if err := checkCardLinkKind(at.Field("kind"), ch.Kind); err != nil {
			return err
		}
	}
	return checkCardBases(at.Field("sources"), ch.Sources, ch.Op == "add")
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
