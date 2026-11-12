package main

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"aluna/minerva/model"
)

type gistOutput struct {
	Summary  string   `json:"summary"`
	Facts    []string `json:"fact_ids"`
	Evidence []struct {
		Alias string `json:"alias"`
		Quote string `json:"quote"`
	} `json:"evidence"`
}
type node struct {
	Ref                   model.MemoryRef `json:"ref"`
	GroupID               string          `json:"group_id"`
	Order                 int             `json:"order"`
	Conversation, Context string
	SourceFrom, SourceTo  *time.Time
	Windows               []model.WorkEpoch
	Premises              []model.MemoryRef
	Evidence              []model.SpanRef
}

func (g group) write(payload []byte) (model.BeliefWrite, error) {
	var out gistOutput
	var w model.BeliefWrite
	if json.Unmarshal(payload, &out) != nil || strings.TrimSpace(out.Summary) == "" || len(out.Summary) > 6000 || len(out.Facts) > 8 || len(out.Evidence) < 1 || len(out.Evidence) > 8 {
		return w, model.ErrInvalid
	}
	if len(g.Facts) > 0 && len(out.Facts) == 0 {
		return w, model.ErrInvalid
	}
	w = model.BeliefWrite{SpaceID: "owner", RequestID: g.ID, Statement: out.Summary, RecordKind: model.RecordNote, Attribution: model.AttributionAssistant, Basis: model.BasisInferred, Status: model.StatusActive, HomeContexts: []string{g.Context}}
	refs := map[string]model.MemoryRef{}
	for _, f := range g.Facts {
		refs[f.Alias] = f.Ref
	}
	seen := map[string]bool{}
	for _, id := range out.Facts {
		ref, ok := refs[id]
		if !ok || seen[id] {
			return w, model.ErrInvalid
		}
		seen[id] = true
		w.Premises = append(w.Premises, ref)
	}
	var input struct {
		Windows []model.WireConversation `json:"windows"`
	}
	if json.Unmarshal([]byte(g.Input), &input) != nil {
		return w, model.ErrInvalid
	}
	texts := map[string]string{}
	for _, window := range input.Windows {
		for _, ev := range window.Events {
			texts[ev.EventID] = ev.Text
		}
	}
	slices := map[string]model.WindowSlice{}
	for _, sl := range g.Slices {
		slices[sl.Alias] = sl
	}
	seenSpans := map[model.SpanRef]bool{}
	for _, ev := range out.Evidence {
		text, ok := texts[ev.Alias]
		sl, hasSlice := slices[ev.Alias]
		if !ok || !hasSlice || ev.Quote == "" || utf8.RuneCountInString(ev.Quote) > 200 {
			return w, model.ErrInvalid
		}
		at := strings.Index(text, ev.Quote)
		if at < 0 || at != strings.LastIndex(text, ev.Quote) {
			return w, model.ErrInvalid
		}
		ref := model.SpanRef{EventID: sl.EventID, Revision: sl.EventRevision, PartIndex: sl.PartIndex, Start: sl.Start + at, End: sl.Start + at + len(ev.Quote), PartSHA256: sl.PartSHA256}
		if seenSpans[ref] {
			return w, model.ErrInvalid
		}
		seenSpans[ref] = true
		w.Evidence = append(w.Evidence, model.EvidenceRef{Span: &ref})
	}
	return w, w.ValidateForRemember()
}
