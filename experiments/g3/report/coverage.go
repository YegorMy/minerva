package report

import (
	"sort"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/experiments/g3/suite"
	"github.com/YegorMy/minerva/model"
)

type partKey struct {
	ev   string
	rev  int64
	part int
}

type ivs map[partKey][][2]int

func (m ivs) add(r model.SpanRef) {
	if r.End > r.Start {
		k := partKey{r.EventID, r.Revision, r.PartIndex}
		m[k] = append(m[k], [2]int{r.Start, r.End})
	}
}

func merge(l [][2]int) [][2]int {
	s := append([][2]int(nil), l...)
	sort.Slice(s, func(i, j int) bool { return s[i][0] < s[j][0] })
	var out [][2]int
	for _, x := range s {
		if n := len(out); n > 0 && x[0] <= out[n-1][1] {
			if x[1] > out[n-1][1] {
				out[n-1][1] = x[1]
			}
			continue
		}
		out = append(out, x)
	}
	return out
}

func (m ivs) merged() ivs {
	o := ivs{}
	for k, l := range m {
		o[k] = merge(l)
	}
	return o
}

// overlap is the number of bytes of [s,e) held by the merged intervals of key k.
func (m ivs) overlap(k partKey, s, e int) int {
	n := 0
	for _, x := range m[k] {
		lo, hi := max(s, x[0]), min(e, x[1])
		if hi > lo {
			n += hi - lo
		}
	}
	return n
}

func total(m ivs) int {
	n := 0
	for _, l := range m {
		for _, x := range l {
			n += x[1] - x[0]
		}
	}
	return n
}

// Coverage is the gold support coverage of one task by the delivered source ranges (the items
// packed into the context) and, separately, by the cited ones. Wrong revision, part or event
// covers nothing; overlap is not counted twice; OR groups of AND spans. A context holding no
// source item at all (memory only) and a gold with no support are not applicable, never 0% or
// 100%. This is a diagnostic: it never says that an answer is right.
func Coverage(g suite.Gold, pc retrieve.PackedContext, cited []retrieve.CitationTarget) CoverageRow {
	return coverage(g, pc, cited, true)
}

// CoverageCell is Coverage for a known arm: a memory cell has no direct-source coverage, and a
// raw or hybrid cell that delivered no matching source is a real zero.
func CoverageCell(cell store.CellKey, g suite.Gold, pc retrieve.PackedContext, cited []retrieve.CitationTarget) CoverageRow {
	if cell.Arm == store.ArmMemory {
		return CoverageRow{}
	}
	return coverage(g, pc, cited, false)
}

func coverage(g suite.Gold, pc retrieve.PackedContext, cited []retrieve.CitationTarget, needSource bool) CoverageRow {
	row := CoverageRow{}
	req := ivs{}
	for _, grp := range g.SupportGroups {
		for _, s := range grp {
			req.add(s.Ref)
		}
	}
	delivered, citedIv := ivs{}, ivs{}
	sources := 0
	for _, id := range pc.Included {
		if t, ok := pc.Map.Resolve(id); ok && t.Span != nil {
			delivered.add(*t.Span)
			sources++
		}
	}
	for _, t := range cited {
		if t.Span != nil {
			citedIv.add(*t.Span)
		}
	}
	req = req.merged()
	if len(req) == 0 || (needSource && sources == 0) {
		return row
	}
	row.Applicable = true
	row.BytesRequired = total(req)
	d, c := delivered.merged(), citedIv.merged()
	for k, l := range req {
		for _, x := range l {
			row.BytesCovered += d.overlap(k, x[0], x[1])
			row.CitedBytesCovered += c.overlap(k, x[0], x[1])
		}
	}
	complete := func(m ivs) bool {
		for _, grp := range g.SupportGroups {
			ok := len(grp) > 0
			for _, s := range grp {
				k := partKey{s.Ref.EventID, s.Ref.Revision, s.Ref.PartIndex}
				if s.Ref.End <= s.Ref.Start || m.overlap(k, s.Ref.Start, s.Ref.End) != s.Ref.End-s.Ref.Start {
					ok = false
				}
			}
			if ok {
				return true
			}
		}
		return false
	}
	row.CompleteGroup, row.CitedCompleteGroup = complete(d), complete(c)
	return row
}

// CoverageRows computes the diagnostic for every task whose retrieval ran, from the durable
// retrieval records and the selected answers' citations. Read-only.
func CoverageRows(runDir string, ap answer.AnswerPlan, sel map[string]answer.SelectedAnswer, goldOf func(id string) (suite.Gold, bool)) ([]CoverageRow, error) {
	var rows []CoverageRow
	for _, t := range ap.Tasks {
		if t.State == answer.StateRetrievalFailed {
			continue
		}
		g, ok := goldOf(string(t.Question))
		if !ok {
			return nil, ident.Fail(ident.CodeIdentityDrift, "gold of "+t.TaskID)
		}
		pc, rec, err := retrieve.LoadRecord(runDir, t.TaskID)
		if err != nil {
			return nil, err
		}
		if rec.PayloadSHA != t.PayloadSHA {
			return nil, ident.Fail(ident.CodeIdentityDrift, "retrieval "+t.TaskID)
		}
		var cited []retrieve.CitationTarget
		if s, ok := sel[t.TaskID]; ok {
			for _, c := range s.Output.Citations {
				if tg, ok := pc.Map.Resolve(retrieve.ContextID(c)); ok {
					cited = append(cited, tg)
				}
			}
		}
		r := CoverageCell(t.Cell, g, pc, cited)
		r.TaskID = t.TaskID
		rows = append(rows, r)
	}
	return rows, nil
}
