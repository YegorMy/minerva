package ownerprobe

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

type judgeInput struct {
	Source     json.RawMessage `json:"source_window"`
	Extraction json.RawMessage `json:"extraction"`
}

func makeTasks(o options, s snapshot, p runner.Profile, prices *pricetable.Table) ([]task, error) {
	var rows map[int]runner.Result
	var prompt, schema []byte
	if o.phase == "judge" {
		var e error
		prompt, e = os.ReadFile(o.prompt)
		if e != nil {
			return nil, e
		}
		schema, e = os.ReadFile(o.schema)
		if e != nil {
			return nil, e
		}
		db, e := rundb.OpenReadOnly(filepath.Join(o.workspace, "extract"))
		if e != nil {
			return nil, e
		}
		defer db.Close()
		scopes, e := db.Scopes()
		if e != nil || len(scopes) != 1 {
			return nil, errors.New("extraction scope missing")
		}
		ts, e := db.Tasks(scopes[0])
		if e != nil {
			return nil, e
		}
		rows = map[int]runner.Result{}
		for _, t := range ts {
			if t.State != rundb.StateAccepted {
				continue
			}
			as, e := db.Attempts(t.TaskID)
			if e != nil {
				return nil, e
			}
			for _, a := range as {
				if a.ID == t.SelectedAttemptID {
					var r runner.Result
					if e = json.Unmarshal([]byte(a.OutputJSON), &r); e != nil {
						return nil, e
					}
					var idx int
					if _, e = fmt.Sscan(t.QID, &idx); e != nil {
						return nil, e
					}
					rows[idx] = r
				}
			}
		}
	}
	var tasks []task
	for _, it := range s.Items {
		req := it.Request
		if o.phase == "judge" {
			r, ok := rows[it.Index]
			if !ok {
				continue
			}
			req = runner.Request{Instructions: string(prompt), Input: string(raw(judgeInput{json.RawMessage(it.Request.Input), r.Payload})), Schema: schema, Limits: runner.Limits{MaxInputBytes: 96 << 10, MaxOutputBytes: 1 << 20, MaxOutputTokens: p.MaxOutputTokens}}
		}
		req.TaskID = "probe-" + o.phase + "-" + hash(raw(struct {
			Parent string
			Index  int
		}{s.ParentPlan, it.Index}))
		req.AttemptID = "preflight"
		req.Labels = nil
		fp, e := runner.Fingerprint(req, p)
		if e != nil {
			return nil, e
		}
		// Byte bound includes both schema and framing, not just the source window.
		priced := req
		priced.Limits.MaxInputBytes = 2*len(raw(req)) + 4096
		reserve, e := prices.Reserve(p, priced)
		if e != nil {
			return nil, e
		}
		tasks = append(tasks, task{Request: req, FP: fp, Reserve: reserve, Item: it})
	}
	return tasks, nil
}

func mapFacts(it item, payload []byte) (extraction.MappedOutput, error) {
	out, e := extraction.DecodeOutput(payload)
	if e != nil {
		return extraction.MappedOutput{}, e
	}
	return extraction.MapOutput(out, extraction.MapParams{SpaceID: "owner", HomeContext: it.Home, WorkKey: it.Work.WorkKey, Epoch: it.Work.Epoch, Window: it.Window, Resolver: model.ResolverVersion, Read: func(s model.WindowSlice) ([]byte, error) {
		for i, v := range it.Window.Slices {
			if v.Alias == s.Alias && v.EventID == s.EventID && v.EventRevision == s.EventRevision && v.PartIndex == s.PartIndex && v.Start == s.Start && v.End == s.End && v.PartSHA256 == s.PartSHA256 {
				return []byte(it.Texts[i]), nil
			}
		}
		return nil, model.ErrConflict
	}})
}

type judgeFact struct {
	LocalID     string                    `json:"local_id"`
	Verdict     string                    `json:"verdict"`
	RoleCorrect bool                      `json:"role_attribution_correct"`
	TimeCorrect bool                      `json:"time_correct"`
	Atomic      bool                      `json:"atomic"`
	Useful      bool                      `json:"useful"`
	Reason      string                    `json:"reason"`
	Evidence    []extraction.ItemEvidence `json:"evidence"`
}
type missingFact struct {
	Statement string                    `json:"statement"`
	Evidence  []extraction.ItemEvidence `json:"evidence"`
}
type judgeOutput struct {
	Overall string        `json:"overall"`
	Items   []judgeFact   `json:"items"`
	Missing []missingFact `json:"missing_facts"`
	Summary string        `json:"summary"`
}

func checkJudge(t task, payload []byte) (judgeOutput, error) {
	var j judgeOutput
	var in judgeInput
	var extracted extraction.ExtractionOutput
	if json.Unmarshal(payload, &j) != nil || json.Unmarshal([]byte(t.Request.Input), &in) != nil || json.Unmarshal(in.Extraction, &extracted) != nil {
		return j, errors.New("judge payload invalid")
	}
	expected := map[string]bool{}
	for _, it := range extracted.Items {
		expected[it.LocalID] = true
	}
	if len(j.Items) != len(expected) {
		return j, errors.New("judge omitted or duplicated extracted facts")
	}
	read := func(s model.WindowSlice) ([]byte, error) {
		for i, v := range t.Item.Window.Slices {
			if v.Alias == s.Alias {
				return []byte(t.Item.Texts[i]), nil
			}
		}
		return nil, model.ErrConflict
	}
	check := func(ev []extraction.ItemEvidence) error {
		r, e := extraction.ResolveEvidence(t.Item.Window, ev, read, model.ResolverVersion)
		if e != nil {
			return e
		}
		if len(ev) == 0 || r.Cause != "" {
			return errors.New("judge evidence did not resolve")
		}
		return nil
	}
	for _, it := range j.Items {
		if !expected[it.LocalID] {
			return j, errors.New("judge unknown or duplicate fact ID")
		}
		delete(expected, it.LocalID)
		if e := check(it.Evidence); e != nil {
			return j, e
		}
	}
	for _, m := range j.Missing {
		if e := check(m.Evidence); e != nil {
			return j, e
		}
	}
	return j, nil
}

type windowReport struct {
	Index        int
	State        string
	Result       runner.Result
	Mapping      *extraction.MappedOutput `json:",omitempty"`
	MappingError string                   `json:",omitempty"`
	Judge        *judgeOutput             `json:",omitempty"`
	JudgeError   string                   `json:",omitempty"`
}
type stageReport struct {
	Version                      string
	Phase                        string
	Scheduled                    int
	States                       map[string]int
	AcceptedFacts, RejectedFacts int
	JudgeCounts                  map[string]int
	Windows                      []windowReport
}

func reportStage(db *rundb.DB, scope string, tasks []task, phase string) (stageReport, error) {
	rep := stageReport{Version: "owner-probe-report/1", Phase: phase, Scheduled: 10, States: map[string]int{}, JudgeCounts: map[string]int{}}
	ts, e := db.Tasks(scope)
	if e != nil {
		return rep, e
	}
	rep.States["unrun"] = 10 - len(ts)
	byID := map[string]task{}
	for _, t := range tasks {
		byID[t.Request.TaskID] = t
	}
	for _, tr := range ts {
		t := byID[tr.TaskID]
		wr := windowReport{Index: t.Item.Index, State: string(tr.State)}
		rep.States[wr.State]++
		as, e := db.Attempts(tr.TaskID)
		if e != nil {
			return rep, e
		}
		for _, a := range as {
			if a.ID == tr.SelectedAttemptID || tr.SelectedAttemptID == "" {
				if e = json.Unmarshal([]byte(a.OutputJSON), &wr.Result); e != nil && a.OutputJSON != "" {
					return rep, e
				}
			}
		}
		if wr.Result.Status == runner.StatusOK {
			if phase == "extract" {
				m, e := mapFacts(t.Item, wr.Result.Payload)
				if e != nil {
					wr.MappingError = e.Error()
				} else {
					wr.Mapping = &m
					rep.AcceptedFacts += len(m.Members())
					rep.RejectedFacts += m.Rejected()
				}
			} else {
				j, e := checkJudge(t, wr.Result.Payload)
				if e != nil {
					wr.JudgeError = e.Error()
					rep.JudgeCounts["invalid_judge"]++
				} else {
					wr.Judge = &j
					rep.JudgeCounts["valid_windows"]++
					rep.JudgeCounts["suggested_missing_facts"] += len(j.Missing)
					for _, f := range j.Items {
						rep.JudgeCounts[f.Verdict]++
						if !f.RoleCorrect {
							rep.JudgeCounts["role_error"]++
						}
						if !f.TimeCorrect {
							rep.JudgeCounts["time_error"]++
						}
						if !f.Atomic {
							rep.JudgeCounts["not_atomic"]++
						}
						if !f.Useful {
							rep.JudgeCounts["not_useful"]++
						}
					}
				}
			}
		}
		rep.Windows = append(rep.Windows, wr)
	}
	return rep, nil
}
