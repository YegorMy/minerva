package pilotrun

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

// DevMeasurements collects one pilot.DevCheckMeasurement per attempt of the dev check: framed
// extraction attempts per (cell, segment), answers, and judge calls (plus zero-call stops).
// It records tokens, cost, latency and protocol outcomes only: no answer text, no verdict and no
// quality statement. Every record is validated.
func (e *Env) DevMeasurements() ([]pilot.DevCheckMeasurement, error) {
	var out []pilot.DevCheckMeasurement
	for _, c := range e.cells() {
		if c.Representation == pilot.Raw {
			continue
		}
		key := c.Key(pilot.DevCaseID, 0)
		dir := e.extractDir(c, pilot.DevCaseID)
		if !artifact.RunExists(dir) {
			continue
		}
		st, err := artifact.ReadJournal(dir)
		if err != nil {
			return nil, err
		}
		for _, id := range st.Order {
			t := st.Tasks[id]
			for i, a := range t.Started {
				m := pilot.DevCheckMeasurement{Key: key, Stage: pilot.StageExtract, Segment: a.SegmentID, Attempt: i + 1, RequestSHA256: a.RequestSHA256, State: pilot.StateUnknown}
				if f, ok := t.Finished[a.AttemptID]; ok {
					m.LatencyMillis = f.ElapsedMS
					m.InputTokens, m.OutputTokens, m.Reasoning = deref(f.RunnerUsage.InputTokens), deref(f.RunnerUsage.OutputTokens), deref(f.RunnerUsage.ReasoningTokens)
					m.UsageKnown = f.RunnerUsage.InputTokens != nil && f.RunnerUsage.OutputTokens != nil
					if c, ok := f.Cost.Known(); ok {
						m.CostNano, m.CostKnown = pilot.NanoUSD(int64(c)/nanoToPico), true
					}
					m.State = stateOf(f.Status)
				}
				out = append(out, m)
			}
		}
	}
	rows, _, err := e.AnswerRows()
	if err != nil {
		return nil, err
	}
	recs := map[pilot.CellKey]bool{}
	for _, r := range rows {
		recs[r.Key] = true
	}
	for _, c := range e.cells() {
		views, err := ReadTasks(e.answerDir(c))
		if err != nil {
			return nil, err
		}
		key := c.Key(pilot.DevCaseID, 0)
		id, _ := AnswerTaskID(e.runID("answer"), key)
		if v := views[id]; v != nil {
			for _, a := range v.Attempts {
				m := pilot.DevCheckMeasurement{Key: key, Stage: pilot.StageAnswer, Attempt: a.N, RequestSHA256: v.Identity, LatencyMillis: a.ElapsedMS,
					InputTokens: deref(a.In), OutputTokens: deref(a.Out), Reasoning: deref(a.Reasoning), State: pilot.StateUnknown,
					UsageKnown: a.In != nil && a.Out != nil}
				if a.Finished {
					m.State = stateOf(a.Status)
					if a.CostPico != nil {
						m.CostNano, m.CostKnown = pilot.NanoUSD(*a.CostPico/nanoToPico), true
					}
					// A runner-ok envelope that the answer protocol rejected is a protocol failure of
					// the technical check, not a successful call.
					if a.Status == runner.StatusOK && !a.Accepted {
						m.State = pilot.StateFailed
					}
				}
				out = append(out, m)
			}
		}
	}
	jviews, err := ReadTasks(e.judgeDir())
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		blind := BlindID(e.BlindSeed, r.Key)
		v := jviews[blind]
		if v == nil {
			continue
		}
		for _, a := range v.Attempts {
			m := pilot.DevCheckMeasurement{Key: r.Key, Stage: pilot.StageJudge, Attempt: a.N, RequestSHA256: v.Identity, LatencyMillis: a.ElapsedMS,
				InputTokens: deref(a.In), OutputTokens: deref(a.Out), State: stateOf(a.Status), Calls: 1, UsageKnown: a.In != nil && a.Out != nil}
			switch {
			case !a.Finished || a.Status == runner.StatusUnknown:
				m.State, m.Outcome = pilot.StateUnknown, "unknown_outcome"
			case a.Status != runner.StatusOK:
				m.Outcome = "failed"
			default:
				m.Outcome = "unparsed"
				if s, _ := payloadVerdict(a.Payload); pilot.ParseVerdict(s) != pilot.VerdictUnparsed {
					m.Outcome = "parsed"
				}
			}
			out = append(out, m)
		}
		if v.Stop != "" && len(v.Attempts) < e.judgeLimit() {
			out = append(out, pilot.DevCheckMeasurement{Key: r.Key, Stage: pilot.StageJudge, Attempt: len(v.Attempts) + 1, RequestSHA256: v.Identity,
				State: pilot.StateBudgetStopped, Outcome: "stopped", Calls: 0})
		}
	}
	for _, m := range out {
		if err := m.Validate(); err != nil {
			return nil, fmt.Errorf("dev measurement %s: %w", m.ID(), err)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out, nil
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func stateOf(s runner.Status) pilot.RowState {
	switch s {
	case runner.StatusOK:
		return pilot.StateOk
	case runner.StatusUnknown:
		return pilot.StateUnknown
	}
	return pilot.StateFailed
}

// WriteDevMeasurements writes measurements.jsonl (one record per attempt) into dir.
func (e *Env) WriteDevMeasurements(dir string) (int, error) {
	ms, err := e.DevMeasurements()
	if err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	for _, m := range ms {
		b, _ := json.Marshal(m)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return len(ms), writeReplace(filepath.Join(dir, "measurements.jsonl"), buf.Bytes())
}
