package answerexec

import (
	"fmt"
	"strconv"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/runner"
)

var defaultLimits = ResultsLimits{JournalBytes: 1 << 30, PlanBytes: 64 << 20, AnswerBytes: 1 << 20}

func readRun(dir string, lim ResultsLimits) (RunFile, error) {
	var r RunFile
	b, err := artifact.ReadInside(dir, RunName, lim.PlanBytes)
	if err != nil {
		return r, err
	}
	if err := artifact.DecodeStrict(b, &r); err != nil {
		return RunFile{}, err
	}
	return r, r.validate()
}

func readPlan(dir string, run RunFile, lim ResultsLimits) (Plan, error) {
	var p Plan
	b, err := artifact.ReadInside(dir, PlanName, lim.PlanBytes)
	if err != nil {
		return p, err
	}
	if artifact.SHA256Hex(b) != run.PlanSHA256 {
		return p, fmt.Errorf("%w: plan file does not match the run descriptor", artifact.ErrFormat)
	}
	if err := artifact.DecodeStrict(b, &p); err != nil {
		return Plan{}, err
	}
	return p, p.validate()
}

// Results reads a run directory read-only and returns one Result per planned Key, in plan
// order. It verifies the descriptor, plan hash, journal and every accepted answer file
// (bounded, symlink-free reads); any defect, including a torn journal tail, is an error and
// never a silently missing result. An attempt left dangling by a crash reads as unknown.
func Results(runDir string) ([]Result, error) { return ResultsWithLimits(runDir, defaultLimits) }

// ResultsWithLimits is Results with explicit per-file limits, enforced before any parsing.
func ResultsWithLimits(runDir string, lim ResultsLimits) ([]Result, error) {
	if lim.JournalBytes <= 0 || lim.PlanBytes <= 0 || lim.AnswerBytes <= 0 {
		return nil, fmt.Errorf("%w: limits must be positive", artifact.ErrFormat)
	}
	run, plan, st, err := load(runDir, lim)
	if err != nil {
		return nil, err
	}
	if st.torn != nil {
		return nil, fmt.Errorf("%w: journal has a torn tail; resume the run to repair it", artifact.ErrFormat)
	}
	out := make([]Result, 0, len(plan.Tasks))
	seen := map[string]bool{}
	for _, pt := range plan.Tasks {
		tid, err := taskID(run.RunID, run.PlanSHA256, pt)
		if err != nil {
			return nil, err
		}
		seen[tid] = true
		r := Result{Key: pt.key(), Status: StatusUnrun}
		if ts := st.tasks[tid]; ts != nil {
			r.Attempts = len(ts.started)
			if err := fillResult(runDir, lim, &r, ts); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	for tid := range st.tasks {
		if !seen[tid] {
			return nil, fmt.Errorf("%w: journal task is not in the plan", artifact.ErrFormat)
		}
	}
	return out, nil
}

func load(runDir string, lim ResultsLimits) (RunFile, Plan, *journalState, error) {
	run, err := readRun(runDir, lim)
	if err != nil {
		return run, Plan{}, nil, err
	}
	plan, err := readPlan(runDir, run, lim)
	if err != nil {
		return run, plan, nil, err
	}
	st, err := readJournal(runDir, lim.JournalBytes)
	return run, plan, st, err
}

func fillResult(runDir string, lim ResultsLimits, r *Result, ts *taskState) error {
	if ts.accepted != "" {
		f := ts.finished[ts.accepted]
		b, err := artifact.ReadInside(runDir, f.OutputRef, lim.AnswerBytes)
		if err != nil {
			return err
		}
		if artifact.SHA256Hex(b) != f.OutputSHA256 || f.OutputRef != artifact.AttemptDir(ts.accepted)+"/output.json" {
			return fmt.Errorf("%w: accepted answer file is not intact", artifact.ErrFormat)
		}
		var a harness.Answer
		if err := artifact.DecodeStrict(b, &a); err != nil {
			return err
		}
		r.Status, r.AcceptedAttempt, r.Answer, r.AnswerSHA256 = StatusAccepted, ts.accepted, &a, f.OutputSHA256
		r.Usage, r.Cost, r.HTTPStatus = f.RunnerUsage, f.Cost, f.HTTPStatus
		return nil
	}
	last := ts.started[len(ts.started)-1]
	f, done := ts.finished[last.AttemptID]
	if !done {
		r.Status, r.ErrorClass = StatusUnknown, ClassUnresolvedAfterStop
		return nil
	}
	r.ErrorClass, r.HTTPStatus, r.Usage, r.Cost = f.ErrorClass, f.HTTPStatus, f.RunnerUsage, f.Cost
	switch f.Status {
	case stFailed:
		r.Status = StatusFailed
	case stProtocolError:
		r.Status = StatusProtocolError
	case stUnknown:
		r.Status = StatusUnknown
	default: // cancelled: no result was produced
		r.Status = StatusUnrun
	}
	return nil
}

// Summarize builds a Summary from a run directory (read-only).
func Summarize(runDir string) (*Summary, error) {
	lim := defaultLimits
	run, plan, st, err := load(runDir, lim)
	if err != nil {
		return nil, err
	}
	s := &Summary{RunID: run.RunID, Planned: len(plan.Tasks), ByStatus: map[Status]int{}, ByErrorClass: map[string]int{}, ByHTTPStatus: map[string]int{}}
	known := artifact.Money(0)
	for _, pt := range plan.Tasks {
		tid, _ := taskID(run.RunID, run.PlanSHA256, pt)
		r := Result{Key: pt.key(), Status: StatusUnrun}
		if ts := st.tasks[tid]; ts != nil {
			r.Attempts = len(ts.started)
			s.AttemptsStarted += len(ts.started)
			if err := fillResult(runDir, lim, &r, ts); err != nil {
				return nil, err
			}
			for _, a := range ts.started {
				f, done := ts.finished[a.AttemptID]
				if !done {
					s.Dangling++
					continue
				}
				if f.ErrorClass != "" {
					s.ByErrorClass[f.ErrorClass]++
					hs := "none"
					if f.HTTPStatus != nil {
						hs = strconv.Itoa(*f.HTTPStatus)
					}
					s.ByHTTPStatus[f.ErrorClass+"/"+hs]++
				}
				switch {
				case f.Cost.UnknownReason != nil && *f.Cost.UnknownReason == "subscription_billing":
					s.SubscriptionCalls++
				default:
					if m, ok := f.Cost.Known(); ok {
						known += m
					} else {
						s.UnknownCost++
					}
				}
				u := f.RunnerUsage
				addSub(&s.InputTokens, u.InputTokens)
				addSub(&s.OutputTokens, u.OutputTokens)
			}
		}
		s.ByStatus[r.Status]++
	}
	s.KnownUSD = known.String()
	if raw, err := artifact.ReadInside(runDir, DiagName, 256<<20); err == nil {
		lines, _, _ := artifact.SplitLines(raw)
		for _, l := range lines {
			switch rowType(l) {
			case "accounting_error":
				s.AccountingErrors++
			case "retry_backoff":
				s.RetryBackoffs++
			}
		}
	}
	return s, nil
}

func addSub(t *runner.Subtotal, v *int64) {
	if v == nil {
		t.UnknownAttempts++
		return
	}
	t.Known += *v
}
