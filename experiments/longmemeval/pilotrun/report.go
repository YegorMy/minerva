package pilotrun

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval/pilot"
)

// ReportSchema names the machine-readable report.
const ReportSchema = "lme-pilot-report/1"

// Block is a judged subset: the exact tally plus both rates. CorrectOverScheduled counts
// unparsed, failed, unknown, unrun, budget_stopped and missing rows as 0; CorrectOverParsed is
// null when nothing was parsed.
type Block struct {
	pilot.JudgeTally
	CorrectOverScheduled float64  `json:"correct_over_all_scheduled"`
	CorrectOverParsed    *float64 `json:"correct_over_parsed"`
}

func block(t pilot.JudgeTally) Block {
	b := Block{JudgeTally: t, CorrectOverScheduled: t.CorrectOverScheduled()}
	if v, ok := t.CorrectOverParsed(); ok {
		b.CorrectOverParsed = &v
	}
	return b
}

// PackStats are packed-memory statistics of a cell over the rows that have a retrieval record.
type PackStats struct {
	Rows      int     `json:"rows"`
	MeanBytes float64 `json:"mean_bytes"`
	MaxBytes  int     `json:"max_bytes"`
	MeanUnits float64 `json:"mean_units"`
}

// HitStats is the evaluator-only turn-level diagnostic: the share of evidence cases whose packed
// units cite at least one has_answer turn. It is not a quality headline.
type HitStats struct {
	EvidenceCases int `json:"evidence_cases"`
	Hits          int `json:"hits"`
}

// CellReport is everything reported for one cell.
type CellReport struct {
	Cell       pilot.Cell       `json:"cell"`
	Overall    Block            `json:"overall"`
	Answerable Block            `json:"answerable"`
	Abstention Block            `json:"abstention"`
	ByType     map[string]Block `json:"by_question_type"`
	Pack       PackStats        `json:"packed_memory"`
	TurnHit    HitStats         `json:"turn_hit_diagnostic"`
	Answers    StageStats       `json:"answers"`
	Judge      StageStats       `json:"judge"`
	Extraction StageStats       `json:"extraction"`
	Retrieval  StageStats       `json:"retrieval"`
}

// StageStats are tokens, latency and counts of a stage for a cell (USD is per stage, below).
type StageStats struct {
	Calls     int   `json:"calls"`
	Rows      int   `json:"rows"`
	InTokens  int64 `json:"input_tokens"`
	OutTokens int64 `json:"output_tokens"`
	LatencyMS int64 `json:"latency_ms_total"`
	Protocol  int   `json:"protocol_errors,omitempty"`
}

// StageUSD is the ledger view of one stage: USD for metered stages, calls for subscription.
type StageUSD struct {
	Stage         string `json:"stage"`
	SettledUSD    string `json:"settled_usd"`
	OpenUSD       string `json:"open_reserved_usd"`
	SubscriptionN int    `json:"subscription_calls,omitempty"`
}

// Report is lme-pilot-report/1.
type Report struct {
	Schema         string             `json:"schema"`
	Label          string             `json:"label"` // haiku-judged, never an official score
	ManifestSHA256 string             `json:"manifest_sha256"`
	Dev            bool               `json:"dev_check"`
	Expected       int                `json:"expected_rows"`
	AnswerRows     pilot.Completeness `json:"answer_completeness"`
	JudgeRows      pilot.Completeness `json:"judge_completeness"`
	Overall        Block              `json:"overall_all_cells"`
	Cells          []CellReport       `json:"cells"`
	Stages         []StageUSD         `json:"stages_usd"`
	Stops          []pilot.BudgetStop `json:"budget_stops,omitempty"`
}

// BuildReport scores the exact expected key set: answers and judgments are checked for
// completeness (duplicates and foreign rows refuse everything); every denominator is the full
// scheduled set.
func (e *Env) BuildReport() (*Report, error) {
	keys, err := e.Keys()
	if err != nil {
		return nil, err
	}
	rows, recs, err := e.AnswerRows()
	if err != nil {
		return nil, err
	}
	prs := make([]pilot.Row, len(rows))
	for i, r := range rows {
		prs[i] = pilot.Row{Key: r.Key, State: r.State}
	}
	ac, err := pilot.CheckCompleteness(keys, prs)
	if err != nil {
		return nil, err
	}
	jrecs, err := e.JudgeRecords()
	if err != nil {
		return nil, err
	}
	jrows := make([]pilot.Row, len(jrecs))
	for i, r := range jrecs {
		if err := r.Validate(); err != nil {
			return nil, err
		}
		jrows[i] = pilot.Row{Key: r.Key, State: r.State}
	}
	jc, err := pilot.CheckCompleteness(keys, jrows)
	if err != nil {
		return nil, err
	}
	rep := &Report{Schema: ReportSchema, Label: pilot.JudgeLabel, ManifestSHA256: e.ManifestSHA, Dev: e.Dev, Expected: len(keys), AnswerRows: ac, JudgeRows: jc}
	tally := func(pred func(pilot.CellKey) bool) (Block, error) {
		var exp []pilot.CellKey
		for _, k := range keys {
			if pred(k) {
				exp = append(exp, k)
			}
		}
		var sub []pilot.JudgeRecord
		for _, r := range jrecs {
			if pred(r.Key) {
				sub = append(sub, r)
			}
		}
		t, err := pilot.Tally(exp, sub)
		return block(t), err
	}
	if rep.Overall, err = tally(func(pilot.CellKey) bool { return true }); err != nil {
		return nil, err
	}
	answerByKey := map[pilot.CellKey]AnswerRow{}
	for _, r := range rows {
		answerByKey[r.Key] = r
	}
	jviews, err := ReadTasks(e.judgeDir())
	if err != nil {
		return nil, fmt.Errorf("report: judge journal: %w", err)
	}
	jblind := map[pilot.CellKey]string{}
	for _, r := range jrecs {
		jblind[r.Key] = r.BlindID
	}
	for _, c := range e.cells() {
		cr := CellReport{Cell: c, ByType: map[string]Block{}}
		inCell := func(k pilot.CellKey) bool {
			return k.Representation == c.Representation && k.ExtractorProfile == c.ExtractorProfile
		}
		if cr.Overall, err = tally(inCell); err != nil {
			return nil, err
		}
		isAbs := func(k pilot.CellKey) bool { return e.Private[k.Case].Abstention }
		if cr.Answerable, err = tally(func(k pilot.CellKey) bool { return inCell(k) && !isAbs(k) }); err != nil {
			return nil, err
		}
		if cr.Abstention, err = tally(func(k pilot.CellKey) bool { return inCell(k) && isAbs(k) }); err != nil {
			return nil, err
		}
		types := map[string]bool{}
		for _, k := range keys {
			if inCell(k) && !isAbs(k) {
				types[e.Private[k.Case].Type] = true
			}
		}
		for ty := range types {
			if cr.ByType[ty], err = tally(func(k pilot.CellKey) bool { return inCell(k) && !isAbs(k) && e.Private[k.Case].Type == ty }); err != nil {
				return nil, err
			}
		}
		var bytesSum, unitsSum int
		for _, k := range keys {
			if !inCell(k) {
				continue
			}
			a := answerByKey[k]
			cr.Answers.Rows++
			cr.Answers.Calls += a.Attempts
			cr.Answers.InTokens += a.InTokens
			cr.Answers.OutTokens += a.OutTokens
			cr.Answers.LatencyMS += a.ElapsedMS
			cr.Answers.Protocol += a.Protocol
			if v := jviews[jblind[k]]; v != nil {
				cr.Judge.Rows++
				for _, at := range v.Attempts {
					cr.Judge.Calls++
					cr.Judge.LatencyMS += at.ElapsedMS
					if at.In != nil {
						cr.Judge.InTokens += *at.In
					}
					if at.Out != nil {
						cr.Judge.OutTokens += *at.Out
					}
				}
			}
			if rr := recs[k]; rr != nil {
				cr.Retrieval.Rows++
				cr.Retrieval.LatencyMS += rr.ElapsedMS
				cr.Pack.Rows++
				bytesSum += rr.PayloadBytes
				unitsSum += rr.PackedUnits
				cr.Pack.MaxBytes = max(cr.Pack.MaxBytes, rr.PayloadBytes)
			}
			if pi := e.Private[k.Case]; !pi.Abstention && len(pi.HitTurns) > 0 {
				cr.TurnHit.EvidenceCases++
				if rr := recs[k]; rr != nil {
					for _, t := range rr.Tuples {
						if pi.HitTurns[[2]int{t.SessionOrdinal, t.TurnOrdinal}] {
							cr.TurnHit.Hits++
							break
						}
					}
				}
			}
		}
		if cr.Pack.Rows > 0 {
			cr.Pack.MeanBytes = float64(bytesSum) / float64(cr.Pack.Rows)
			cr.Pack.MeanUnits = float64(unitsSum) / float64(cr.Pack.Rows)
		}
		if c.Representation != pilot.Raw {
			if cr.Extraction, err = e.extractionStats(c); err != nil {
				return nil, err
			}
		}
		rep.Cells = append(rep.Cells, cr)
	}
	t, err := e.Ledger.Totals()
	if err != nil {
		return nil, fmt.Errorf("report: ledger cannot be read or replayed: %w", err)
	}
	{
		for _, st := range []string{"answer", "judge", "devcheck", "devcheck-judge"} {
			rep.Stages = append(rep.Stages, stageUSD(t, st))
		}
		for _, c := range e.cells() {
			if c.Representation != pilot.Raw {
				rep.Stages = append(rep.Stages, stageUSD(t, "extract:"+c.ExtractorProfile))
			}
		}
		rep.Stages = dedupeStages(rep.Stages)
	}
	s, err := e.loadStops()
	if err != nil {
		return nil, fmt.Errorf("report: budget stops: %w", err)
	}
	rep.Stops = s.Stops
	return rep, nil
}

func stageUSD(t artifact.Totals, stage string) StageUSD {
	st := t.ByStage[stage]
	return StageUSD{Stage: stage, SettledUSD: st.Settled.String(), OpenUSD: st.Open.String(), SubscriptionN: t.SubscriptionStage[stage].Calls}
}

func dedupeStages(in []StageUSD) []StageUSD {
	seen := map[string]bool{}
	var out []StageUSD
	for _, s := range in {
		if seen[s.Stage] || (s.SettledUSD == "0" && s.OpenUSD == "0" && s.SubscriptionN == 0) {
			continue
		}
		seen[s.Stage] = true
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Stage < out[j].Stage })
	return out
}

// extractionStats sums the E1 journals of a cell's per-case runs (tokens and latency only).
func (e *Env) extractionStats(c pilot.Cell) (StageStats, error) {
	var s StageStats
	for _, id := range e.Cases {
		dir := e.extractDir(c, id)
		if !artifact.RunExists(dir) {
			continue
		}
		st, err := artifact.ReadJournal(dir)
		if err != nil {
			return s, fmt.Errorf("report: extraction journal of %s/%s: %w", cellName(c), id, err)
		}
		s.Rows++
		for _, t := range st.Tasks {
			for _, a := range t.Started {
				s.Calls++
				if f, ok := t.Finished[a.AttemptID]; ok {
					s.LatencyMS += f.ElapsedMS
					if f.RunnerUsage.InputTokens != nil {
						s.InTokens += *f.RunnerUsage.InputTokens
					}
					if f.RunnerUsage.OutputTokens != nil {
						s.OutTokens += *f.RunnerUsage.OutputTokens
					}
				}
			}
		}
	}
	return s, nil
}

// WriteReport writes the JSON report and a short markdown summary into dir.
func WriteReport(dir string, r *Report) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := writeReplace(filepath.Join(dir, "report.json"), b); err != nil {
		return err
	}
	return writeReplace(filepath.Join(dir, "report.md"), []byte(r.Markdown()))
}

func pct(v float64) string { return fmt.Sprintf("%.1f%%", 100*v) }

func parsedPct(b Block) string {
	if b.CorrectOverParsed == nil {
		return "n/a"
	}
	return pct(*b.CorrectOverParsed)
}

// Markdown renders the short summary.
func (r *Report) Markdown() string {
	var s strings.Builder
	title := "LongMemEval pilot"
	if r.Dev {
		title = "LongMemEval dev check (measurement only, not a quality result)"
	}
	fmt.Fprintf(&s, "# %s\n\nScores are %s, not an official LongMemEval score. Denominator: all %d scheduled rows.\n\n", title, r.Label, r.Expected)
	fmt.Fprintf(&s, "Answers: %d/%d present, complete=%v. Judgments: %d/%d present, complete=%v.\n\n", r.Expected-len(r.AnswerRows.Missing), r.Expected, r.AnswerRows.Complete,
		r.Expected-len(r.JudgeRows.Missing), r.Expected, r.JudgeRows.Complete)
	s.WriteString("| cell | correct/all | correct/parsed | n | unparsed | failed | unknown | unrun | stopped | missing |\n|---|---|---|---|---|---|---|---|---|---|\n")
	row := func(name string, b Block) {
		fmt.Fprintf(&s, "| %s | %s | %s | %d | %d | %d | %d | %d | %d | %d |\n", name, pct(b.CorrectOverScheduled), parsedPct(b), b.Scheduled, b.Unparsed, b.Failed, b.Unknown, b.Unrun, b.Stopped, b.Missing)
	}
	row("all cells", r.Overall)
	for _, c := range r.Cells {
		n := string(c.Cell.Representation)
		if c.Cell.ExtractorProfile != "" {
			n += "/" + c.Cell.ExtractorProfile
		}
		row(n, c.Overall)
		row("&nbsp;&nbsp;answerable", c.Answerable)
		row("&nbsp;&nbsp;abstention", c.Abstention)
		var types []string
		for t := range c.ByType {
			types = append(types, t)
		}
		sort.Strings(types)
		for _, t := range types {
			row("&nbsp;&nbsp;"+t, c.ByType[t])
		}
	}
	s.WriteString("\n| cell | packed bytes (mean/max) | packed units | answer tokens in/out | answer ms | turn hit (diagnostic) |\n|---|---|---|---|---|---|\n")
	for _, c := range r.Cells {
		n := string(c.Cell.Representation) + "/" + c.Cell.ExtractorProfile
		fmt.Fprintf(&s, "| %s | %.0f / %d | %.1f | %d / %d | %d | %d/%d |\n", n, c.Pack.MeanBytes, c.Pack.MaxBytes, c.Pack.MeanUnits, c.Answers.InTokens, c.Answers.OutTokens,
			c.Answers.LatencyMS, c.TurnHit.Hits, c.TurnHit.EvidenceCases)
	}
	s.WriteString("\n| stage | settled USD | open reserved USD | subscription calls |\n|---|---|---|---|\n")
	for _, st := range r.Stages {
		fmt.Fprintf(&s, "| %s | %s | %s | %d |\n", st.Stage, st.SettledUSD, st.OpenUSD, st.SubscriptionN)
	}
	for _, b := range r.Stops {
		fmt.Fprintf(&s, "\nBudget stop %s: %d rows unexecuted (kept in the denominator).\n", b.Stage, len(b.Unexecuted))
	}
	return s.String()
}

var _ = os.Stdout
