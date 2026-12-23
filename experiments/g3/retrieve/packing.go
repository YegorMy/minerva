package retrieve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/model"
)

const (
	payloadOpen  = `{"items":[`
	payloadClose = `]}`
)

type entry struct {
	id     ContextID
	json   []byte
	target CitationTarget
}

func marshalCompact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func timeFields(t *time.Time, p model.TimePrecision) (string, string) {
	if t == nil {
		return "", ""
	}
	if s, ok := RenderTime(*t, p); ok {
		return s, string(p)
	}
	return "", ""
}

type spanKey struct {
	ev         string
	rev        int64
	part, a, b int
}

func keyOf(s model.SpanRef) spanKey {
	return spanKey{s.EventID, s.Revision, s.PartIndex, s.Start, s.End}
}

// Pack is pure and deterministic: round-robin over the policy's queues, whole-item packing into
// ContextCapBytes of the exact serialized payload. Exact duplicates (span ref+revision+range,
// memory ref) keep the first occurrence; overlapping different spans are never merged.
func Pack(p RetrievalPolicy, c Candidates) (PackedContext, error) {
	labels := map[string]string{}
	for _, m := range c.Memory {
		for _, e := range m.Scope.Entities {
			if _, ok := labels[e]; !ok {
				labels[e] = fmt.Sprintf("e%d", len(labels)+1)
			}
		}
	}
	type cand struct {
		wire   WireItem
		target CitationTarget
		span   *model.SpanRef
		mem    *model.MemoryRef
	}
	queues := map[string][]cand{}
	for i := range c.Raw {
		r := c.Raw[i]
		w := WireItem{Kind: "source", Text: r.Text, Role: r.Role}
		w.SourceTime, w.SourceTimePrecision = timeFields(r.Time.At, r.Time.Precision)
		queues["raw"] = append(queues["raw"], cand{wire: w, span: &r.Span, target: CitationTarget{Span: &r.Span, TextSHA: ident.HashBytes([]byte(r.Text))}})
	}
	for i := range c.Memory {
		m := c.Memory[i]
		w := WireItem{Kind: "belief", Text: m.Text, Attribution: string(m.Attribution), Basis: string(m.Basis), Status: m.Status, RecordKind: m.RecordKind}
		switch {
		case m.Scope.Global:
			w.Scope = &WireScope{Global: true, Note: m.Scope.Note}
		case len(m.Scope.Entities) > 0 || m.Scope.Note != "":
			ws := &WireScope{Note: m.Scope.Note}
			for _, e := range m.Scope.Entities {
				ws.Entities = append(ws.Entities, labels[e])
			}
			sort.Strings(ws.Entities)
			w.Scope = ws
		}
		w.OccurredAt, w.OccurredAtPrecision = timeFields(m.OccurredAt, m.OccurredAtPrecision)
		w.ValidFrom, w.ValidFromPrecision = timeFields(m.ValidFrom, m.ValidFromPrecision)
		w.ValidUntil, w.ValidUntilPrecision = timeFields(m.ValidUntil, m.ValidUntilPrecision)
		queues["memory"] = append(queues["memory"], cand{wire: w, mem: &m.Ref, target: CitationTarget{Mem: &m.Ref, TextSHA: ident.HashBytes([]byte(m.Text))}})
	}
	for i := range c.Evidence {
		e := c.Evidence[i]
		w := WireItem{Kind: "source", Text: e.Text, Role: e.Role}
		w.SourceTime, w.SourceTimePrecision = timeFields(e.Time.At, e.Time.Precision)
		queues["evidence"] = append(queues["evidence"], cand{wire: w, span: &e.Span, target: CitationTarget{Span: &e.Span, TextSHA: ident.HashBytes([]byte(e.Text))}})
	}

	var ranked []entry
	seenSpan, seenMem := map[spanKey]bool{}, map[model.MemoryRef]bool{}
	for more := true; more; {
		more = false
		for _, name := range p.PackOrder {
			for len(queues[name]) > 0 {
				cd := queues[name][0]
				queues[name] = queues[name][1:]
				if cd.span != nil && seenSpan[keyOf(*cd.span)] || cd.mem != nil && seenMem[*cd.mem] {
					continue
				}
				if cd.span != nil {
					seenSpan[keyOf(*cd.span)] = true
				} else {
					seenMem[*cd.mem] = true
				}
				if len(ranked) >= 999 {
					return PackedContext{}, ident.Fail(ident.CodeOversize, "candidates")
				}
				cd.wire.ID = fmt.Sprintf("c%03d", len(ranked)+1)
				b, err := marshalCompact(cd.wire)
				if err != nil {
					return PackedContext{}, err
				}
				ranked = append(ranked, entry{id: ContextID(cd.wire.ID), json: b, target: cd.target})
				more = true
				break
			}
		}
		for _, name := range p.PackOrder { // omitted queues are not delivered
			more = more || len(queues[name]) > 0
		}
	}

	pc := PackedContext{Map: CitationMap{m: map[ContextID]CitationTarget{}}}
	d := &pc.Diag
	d.Ranked, d.Included, d.Oversized, d.BudgetDropped = []ContextID{}, []ContextID{}, []ContextID{}, []ContextID{}
	d.Routes, d.Holes, d.PlanUnknown = append([]RouteStatus{}, c.Routes...), c.Holes, c.PlanUnknown
	var body [][]byte
	size := len(payloadOpen) + len(payloadClose)
	for _, e := range ranked {
		pc.Map.m[e.id] = e.target
		d.Ranked = append(d.Ranked, e.id)
		add := len(e.json)
		if len(body) > 0 {
			add++
		}
		switch {
		case len(payloadOpen)+len(e.json)+len(payloadClose) > p.ContextCapBytes:
			d.Oversized = append(d.Oversized, e.id)
		case size+add > p.ContextCapBytes:
			d.BudgetDropped = append(d.BudgetDropped, e.id)
		default:
			size += add
			body = append(body, e.json)
			d.Included = append(d.Included, e.id)
		}
	}
	pc.Payload = []byte(payloadOpen + string(bytes.Join(body, []byte(","))) + payloadClose)
	pc.PayloadSHA = ident.HashBytes(pc.Payload)
	pc.Included, pc.Delivered = append([]ContextID{}, d.Included...), len(body)
	pc.Reason = reasonOf(pc.Delivered, len(ranked), c)
	return pc, nil
}

func reasonOf(delivered, ranked int, c Candidates) EmptyReason {
	partial := c.Holes > 0 || c.PlanUnknown
	failed := false
	for _, r := range c.Routes {
		partial = partial || r.Partial || r.Status == "partial" || r.Status == "lagging"
		failed = failed || r.Status == "failed" || r.Status == "unavailable"
	}
	switch {
	case delivered > 0:
		return ReasonNone
	case failed:
		return ReasonRouteFailed
	case ranked > 0:
		return ReasonAllBudgetDropped
	case partial:
		return ReasonPartialEmpty
	}
	return ReasonNoMatches
}
