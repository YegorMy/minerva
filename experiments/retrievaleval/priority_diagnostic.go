package eval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
)

// queryMemo lives only within a synthetic eval case. The dense reference reuses
// precisely the primary query vector; it does not make a second provider call.
type queryMemo struct {
	embed.Embedder
	texts   []string
	vectors [][]float32
}

func cloneVectors(v [][]float32) [][]float32 {
	out := make([][]float32, len(v))
	for i := range v {
		out[i] = slices.Clone(v[i])
	}
	return out
}

func (m *queryMemo) reset() { m.texts, m.vectors = nil, nil }

func (m *queryMemo) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	if err := ctx.Err(); err != nil {
		return nil, knownZeroUsage(), err
	}
	if kind == embed.KindQuery && m.vectors != nil && slices.Equal(texts, m.texts) {
		return cloneVectors(m.vectors), knownZeroUsage(), nil
	}
	v, u, err := m.Embedder.Embed(ctx, kind, texts)
	if kind == embed.KindQuery && err == nil {
		m.texts, m.vectors = slices.Clone(texts), cloneVectors(v)
	}
	return v, u, err
}

type PriorityDiagnostic struct {
	RuleEligible         bool                        `json:"rule_eligible"`
	RuleApplied          bool                        `json:"rule_applied"`
	Moved                bool                        `json:"moved"`
	CandidateLimited     bool                        `json:"candidate_limited"`
	Promoted             *model.SpanRef              `json:"promoted,omitempty"`
	PromotedIsGold       *bool                       `json:"promoted_is_gold"`
	DenseCompleteSupport *bool                       `json:"dense_complete_support"`
	DisplacedGold        *bool                       `json:"displaced_gold"`
	DenseElapsedMS       float64                     `json:"dense_reference_ms"`
	DiagnosticMS         float64                     `json:"diagnostic_ms"`
	DenseOutcome         string                      `json:"dense_outcome"`
	DenseEvidence        *model.SearchEvidenceResult `json:"dense_evidence,omitempty"`
}

func sameSpan(a, b model.SpanRef) bool {
	a.PartSHA256, b.PartSHA256 = "", ""
	return a == b
}

func measurePriorityDiagnostic(ctx context.Context, e *environment, corpus Corpus, c Case, limit int, r *Result) error {
	d := &PriorityDiagnostic{}
	r.PriorityDiagnostic = d
	diagnosticStart := time.Now()
	defer func() { d.DiagnosticMS = float64(time.Since(diagnosticStart).Microseconds()) / 1000 }()
	for _, route := range r.Evidence.Coverage.Routes {
		if route.Name == "lexical" {
			d.RuleEligible = route.Status != model.RouteStatusDisabled
		}
	}
	d.CandidateLimited = slices.Contains(strings.Split(r.Evidence.Coverage.TruncationReason, ","), "identifier_candidates")
	for _, h := range r.Evidence.Hits {
		if slices.Contains(h.Routes, "lexical") {
			if d.Promoted != nil || h.Rank != 1 || len(h.Spans) != 1 {
				return errors.New("invalid_identifier_priority_provenance")
			}
			span := h.Spans[0]
			d.RuleApplied, d.Promoted = true, &span
		}
	}
	previous := e.strategy
	e.strategy = model.StrategyDenseOnlyV1
	defer func() { e.strategy = previous }()
	reference := Result{}
	start := time.Now()
	err := measureSearch(ctx, e, corpus, c, limit, &reference)
	d.DenseElapsedMS = float64(time.Since(start).Microseconds()) / 1000
	d.DenseEvidence, d.DenseOutcome = reference.Evidence, reference.Outcome
	if err != nil {
		d.DenseOutcome = "error"
		return errors.New("dense_reference_failed")
	}
	for _, check := range reference.Checks {
		if !check.Pass {
			d.DenseOutcome = "failed"
			return errors.New("dense_reference_failed")
		}
	}
	if d.Promoted != nil {
		d.Moved = len(reference.Evidence.Hits) == 0 || !sameSpan(*d.Promoted, reference.Evidence.Hits[0].Spans[0])
	}
	d.DenseCompleteSupport = reference.Metrics.CompleteSupport
	if e.profile == ProfileB3Contract || c.NoMatch {
		return nil // No semantic diagnostic scores for fake vectors or absence probes.
	}
	if reference.Metrics.CompleteSupport != nil && r.Metrics.CompleteSupport != nil {
		displaced := *reference.Metrics.CompleteSupport && !*r.Metrics.CompleteSupport
		d.DisplacedGold = &displaced
	}
	if d.Promoted != nil {
		gold := false
		page := searchPage{Evidence: &model.SearchEvidenceResult{Hits: []model.EvidenceHit{{Spans: []model.SpanRef{*d.Promoted}}}}}
		for _, set := range c.Supports {
			for _, key := range set {
				ref, err := lookup(ctx, e.service, corpus, key)
				if err != nil || key.Span == nil {
					return errors.New("priority_gold_lookup")
				}
				covered, _, err := exactSupportCovered(ctx, e, ref, key.Span, page)
				if err != nil {
					return err
				}
				gold = gold || covered
			}
		}
		d.PromotedIsGold = &gold
	}
	return nil
}

func writePriorityMarkdown(b *strings.Builder, cases []Result) {
	b.WriteString("\nIdentifier-priority diagnostics use the same query vector and generation IDs. Applied means an identifier-verified span was emitted; moved distinguishes a changed first rank. Gold means full coverage of at least one expected support. Lost support means the dense reference completed a sufficient support set that this result did not.\n\n")
	b.WriteString("| Case | Category | Eligible | Applied | Moved | Promoted is gold | Lost support | Candidate cap |\n|---|---|---|---|---|---|---|---|\n")
	groups := map[string][]*PriorityDiagnostic{}
	for _, c := range cases {
		d := c.PriorityDiagnostic
		groups[c.Category] = append(groups[c.Category], d)
		if d == nil {
			fmt.Fprintf(b, "| %s | %s | unmeasured | unmeasured | unmeasured | unmeasured | unmeasured | unmeasured |\n", c.CaseID, c.Category)
			continue
		}
		fmt.Fprintf(b, "| %s | %s | %t | %t | %t | %s | %s | %t |\n", c.CaseID, c.Category, d.RuleEligible, d.RuleApplied, d.Moved, boolText(d.PromotedIsGold), boolText(d.DisplacedGold), d.CandidateLimited)
	}
	b.WriteString("\n| Category | Cases | Applied | Moved | Gold / measured promotions | Lost / measured supports | Reference missing/failed |\n|---|---|---|---|---|---|---|\n")
	var names []string
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		applied, moved, gold, goldN, lost, lostN, missing := 0, 0, 0, 0, 0, 0, 0
		for _, d := range groups[name] {
			if d == nil || (d.DenseOutcome != "measured" && d.DenseOutcome != "passed") {
				missing++
				continue
			}
			if d.RuleApplied {
				applied++
			}
			if d.Moved {
				moved++
			}
			if d.PromotedIsGold != nil {
				goldN++
				if *d.PromotedIsGold {
					gold++
				}
			}
			if d.DisplacedGold != nil {
				lostN++
				if *d.DisplacedGold {
					lost++
				}
			}
		}
		rat := func(n, denom int) string {
			if denom == 0 {
				return "unmeasured"
			}
			return fmt.Sprintf("%d/%d", n, denom)
		}
		fmt.Fprintf(b, "| %s | %d | %d | %d | %s | %s | %d |\n", name, len(groups[name]), applied, moved, rat(gold, goldN), rat(lost, lostN), missing)
	}
}
