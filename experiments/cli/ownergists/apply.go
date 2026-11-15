package ownergists

import (
	"encoding/json"
	"errors"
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
	if json.Unmarshal(payload, &out) != nil {
		return w, badSupport("gist_json")
	}
	if strings.TrimSpace(out.Summary) == "" {
		return w, badSupport("gist_summary_empty")
	}
	if len(out.Summary) > 6000 {
		return w, badSupport("gist_summary_bytes")
	}
	if len(out.Facts) > 8 {
		return w, badSupport("gist_fact_limit")
	}
	if len(out.Evidence) < 1 || len(out.Evidence) > 8 {
		return w, badSupport("gist_evidence_count")
	}
	if len(g.Facts) > 0 && len(out.Facts) == 0 {
		return w, badSupport("gist_missing_premises")
	}
	w = model.BeliefWrite{SpaceID: "owner", RequestID: g.ID, Statement: out.Summary, RecordKind: model.RecordNote, Attribution: model.AttributionAssistant, Basis: model.BasisInferred, Status: model.StatusActive, HomeContexts: []string{g.Context}}
	refs := map[string]model.MemoryRef{}
	for _, f := range g.Facts {
		refs[f.Alias] = f.Ref
	}
	seen := map[string]bool{}
	for _, id := range out.Facts {
		ref, ok := refs[id]
		if !ok {
			return w, badSupport("gist_unknown_fact")
		}
		if seen[id] {
			return w, badSupport("gist_duplicate_fact")
		}
		seen[id] = true
		w.Premises = append(w.Premises, ref)
	}
	var input struct {
		Windows []model.WireConversation `json:"windows"`
	}
	if json.Unmarshal([]byte(g.Input), &input) != nil {
		return w, badSupport("gist_plan_input")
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
		if !ok || !hasSlice {
			return w, badSupport("gist_unknown_alias")
		}
		if ev.Quote == "" {
			return w, badSupport("gist_quote_empty")
		}
		if utf8.RuneCountInString(ev.Quote) > 200 {
			return w, badSupport("gist_quote_limit")
		}
		at, end := 0, 0
		if g.Resolver == quoteResolverVersion {
			var code string
			at, end, code = resolveQuote(text, ev.Quote)
			if code != "" {
				return w, badSupport(code)
			}
		} else if g.Resolver == "" {
			at = strings.Index(text, ev.Quote)
			if at < 0 {
				return w, badSupport("gist_quote_not_found")
			}
			if at != strings.LastIndex(text, ev.Quote) {
				return w, badSupport("gist_quote_ambiguous")
			}
			end = at + len(ev.Quote)
		} else {
			return w, badSupport("gist_plan_input")
		}
		ref := model.SpanRef{EventID: sl.EventID, Revision: sl.EventRevision, PartIndex: sl.PartIndex, Start: sl.Start + at, End: sl.Start + end, PartSHA256: sl.PartSHA256}
		if seenSpans[ref] {
			return w, badSupport("gist_duplicate_span")
		}
		seenSpans[ref] = true
		w.Evidence = append(w.Evidence, model.EvidenceRef{Span: &ref})
	}
	if err := w.ValidateForRemember(); err != nil {
		return w, badSupport("gist_native_write")
	}
	return w, nil
}

// Support errors are fixed codes; never include a model quote or source content.
type supportError string

func (e supportError) Error() string { return string(e) }
func (e supportError) Unwrap() error { return model.ErrInvalid }
func badSupport(code string) error   { return supportError(code) }
func supportCode(err error) string {
	var e supportError
	if errors.As(err, &e) {
		return string(e)
	}
	return "invalid_gist_support"
}
