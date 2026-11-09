package pilotrun

import (
	"fmt"

	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

// StopProtocolExhausted marks a v2 task whose attempts all ended in confirmed protocol failures.
const StopProtocolExhausted = "protocol_exhausted"

// V2Attempt is one judge v2 attempt as read back from the journal. Nothing received is dropped:
// the raw verdict string and the diagnostic explanation are kept for every attempt.
type V2Attempt struct {
	N           int           `json:"n"`
	Ref         string        `json:"ref"`
	Status      runner.Status `json:"status"`
	ErrorCode   string        `json:"error_code,omitempty"`
	Received    bool          `json:"received"` // an ok payload with an extractable verdict
	RawVerdict  string        `json:"raw_verdict,omitempty"`
	Parsed      pilot.Verdict `json:"parsed,omitempty"`
	Explanation string        `json:"explanation,omitempty"`
	Diagnostics []string      `json:"diagnostics,omitempty"`
}

// V2Record is the durable judgment of one scheduled key by judge v2. The verdict is derived from
// the retained raw verdict by ParseVerdict, so it can always be recomputed.
//
//   - ok: the final attempt has a parsed yes/no; it is terminal whatever its explanation says.
//   - unparsed: all attempts used and the final response carries an unparsable verdict.
//   - failed: the final attempt has no response (transport, or protocol failures exhausted).
//   - unknown: the final attempt's outcome is unknown.
//   - budget_stopped: the next attempt was denied (call cap / budget); history is kept.
//   - unrun: not eligible (no accepted parent answer); never judged.
type V2Record struct {
	Key          pilot.CellKey  `json:"key"`
	State        pilot.RowState `json:"state"`
	BlindID      string         `json:"blind_id"`
	PromptID     string         `json:"prompt_id"`
	AttemptLimit int            `json:"attempt_limit"`
	Attempts     []V2Attempt    `json:"attempts,omitempty"`
	Verdict      pilot.Verdict  `json:"verdict,omitempty"`
	RawVerdict   string         `json:"raw_verdict,omitempty"`
	Explanation  string         `json:"explanation,omitempty"`
	Diagnostics  []string       `json:"diagnostics,omitempty"`
	StopReason   string         `json:"stop_reason,omitempty"`
	Error        string         `json:"error,omitempty"`
}

// Outcome is the single label of the record used in comparisons: yes, no, unparsed or the state.
func (r V2Record) Outcome() string {
	if r.State == pilot.StateOk {
		return string(r.Verdict)
	}
	return string(r.State)
}

func v2AttemptOf(a AttemptView, blind string) V2Attempt {
	out := V2Attempt{N: a.N, Ref: fmt.Sprintf("judge-v2-journal:%s#%d", blind, a.N), Status: a.Status, ErrorCode: a.ErrorCode}
	if a.Status == runner.StatusOK {
		if env, ok := pilot.ParseJudgeEnvelope(a.Payload); ok {
			out.Received, out.RawVerdict, out.Explanation, out.Diagnostics = true, env.Verdict, env.Explanation, env.Diagnostics
			out.Parsed = pilot.ParseVerdict(env.Verdict)
		}
	}
	return out
}

// JudgeV2RecordOf derives the record of one eligible task from the replayed journal. A task with
// no terminal state has no record and counts as missing.
func JudgeV2RecordOf(key pilot.CellKey, blind, promptID string, limit int, v *TaskView) (V2Record, bool) {
	rec := V2Record{Key: key, BlindID: blind, PromptID: promptID, AttemptLimit: limit}
	if v == nil {
		return rec, false
	}
	n := min(len(v.Attempts), limit)
	for i := 0; i < n; i++ {
		rec.Attempts = append(rec.Attempts, v2AttemptOf(v.Attempts[i], blind))
	}
	stop := ""
	if v.Stop != "" {
		stop = stopReason(v.Stop)
	}
	if n == 0 {
		if stop == "" {
			return rec, false
		}
		rec.State, rec.StopReason = pilot.StateBudgetStopped, stop
		return rec, true
	}
	last := rec.Attempts[n-1]
	if !v.Attempts[n-1].Finished {
		return rec, false
	}
	setFinal := func() {
		rec.RawVerdict, rec.Explanation, rec.Diagnostics = last.RawVerdict, last.Explanation, last.Diagnostics
	}
	switch {
	case last.Received && (last.Parsed == pilot.VerdictYes || last.Parsed == pilot.VerdictNo):
		rec.State, rec.Verdict = pilot.StateOk, last.Parsed
		setFinal()
	case last.Status == runner.StatusUnknown:
		rec.State, rec.StopReason, rec.Error = pilot.StateUnknown, pilot.StopUnknown, last.ErrorCode
	case last.Status != runner.StatusOK:
		protocol := JudgeV2RetryOn(last.Status, runner.ErrorCode(last.ErrorCode))
		switch {
		case !protocol:
			rec.State, rec.StopReason, rec.Error = pilot.StateFailed, pilot.StopTransport, last.ErrorCode
		case n >= limit:
			rec.State, rec.StopReason, rec.Error = pilot.StateFailed, StopProtocolExhausted, last.ErrorCode
		case stop != "":
			rec.State, rec.StopReason, rec.Error = pilot.StateBudgetStopped, stop, last.ErrorCode
		default:
			return rec, false
		}
	default: // received, verdict not parsable
		setFinal()
		switch {
		case n >= limit:
			rec.State, rec.Verdict = pilot.StateUnparsed, pilot.VerdictUnparsed
		case stop != "":
			rec.State, rec.StopReason = pilot.StateBudgetStopped, stop
		default:
			return rec, false
		}
	}
	return rec, true
}

// Validate checks identity, coupling and history retention of a v2 record.
func (r V2Record) Validate() error {
	if err := r.Key.Validate(); err != nil {
		return err
	}
	if r.BlindID == "" {
		return fmt.Errorf("judge v2 record %s: empty blind id", r.Key)
	}
	if err := (pilot.JudgeRequest{BlindID: r.BlindID, PromptID: r.PromptID, Question: "q", Gold: "g"}).Validate(); err != nil {
		return fmt.Errorf("judge v2 record %s: %w", r.Key, err)
	}
	if r.AttemptLimit < 1 || r.AttemptLimit > pilot.JudgeMaxAttempts || len(r.Attempts) > r.AttemptLimit {
		return fmt.Errorf("judge v2 record %s: attempts exceed the limit", r.Key)
	}
	for i, a := range r.Attempts {
		if a.N != i+1 || a.Ref == "" {
			return fmt.Errorf("judge v2 record %s: attempt history is not sequential", r.Key)
		}
		if a.Received && a.Parsed != pilot.ParseVerdict(a.RawVerdict) {
			return fmt.Errorf("judge v2 record %s: attempt %d parsed verdict does not match its raw verdict", r.Key, a.N)
		}
		if i < len(r.Attempts)-1 && (a.Parsed == pilot.VerdictYes || a.Parsed == pilot.VerdictNo) {
			return fmt.Errorf("judge v2 record %s: a parsed verdict was retried", r.Key)
		}
	}
	n := len(r.Attempts)
	var last V2Attempt
	if n > 0 {
		last = r.Attempts[n-1]
	}
	if r.State != pilot.StateOk && n > 0 && last.Received && (last.Parsed == pilot.VerdictYes || last.Parsed == pilot.VerdictNo) {
		return fmt.Errorf("judge v2 record %s: a parsed %s verdict is hidden under state %q", r.Key, last.Parsed, r.State)
	}
	switch r.State {
	case pilot.StateOk:
		if n == 0 || !last.Received || (last.Parsed != pilot.VerdictYes && last.Parsed != pilot.VerdictNo) || r.Verdict != last.Parsed || r.StopReason != "" || r.RawVerdict != last.RawVerdict {
			return fmt.Errorf("judge v2 record %s: ok needs a parsed final response and no stop", r.Key)
		}
	case pilot.StateUnparsed:
		if n != r.AttemptLimit || !last.Received || last.Parsed != pilot.VerdictUnparsed || r.Verdict != pilot.VerdictUnparsed || r.StopReason != "" {
			return fmt.Errorf("judge v2 record %s: unparsed needs every attempt used and an unparsable final response", r.Key)
		}
	case pilot.StateBudgetStopped:
		if (r.StopReason != pilot.StopCallCap && r.StopReason != pilot.StopBudget) || n >= r.AttemptLimit || r.Verdict != "" {
			return fmt.Errorf("judge v2 record %s: budget_stopped needs a cap/budget reason, a verdict-free record and attempts below the limit", r.Key)
		}
	case pilot.StateFailed:
		if n < 1 || last.Received || r.Verdict != "" || (r.StopReason != pilot.StopTransport && r.StopReason != StopProtocolExhausted) {
			return fmt.Errorf("judge v2 record %s: failed needs a last attempt without a response", r.Key)
		}
		if r.StopReason == StopProtocolExhausted && n != r.AttemptLimit {
			return fmt.Errorf("judge v2 record %s: protocol_exhausted needs every attempt used", r.Key)
		}
	case pilot.StateUnknown:
		if n < 1 || last.Received || r.Verdict != "" || r.StopReason != pilot.StopUnknown {
			return fmt.Errorf("judge v2 record %s: unknown needs a last attempt with an unknown outcome", r.Key)
		}
	case pilot.StateUnrun:
		if n != 0 || r.Verdict != "" {
			return fmt.Errorf("judge v2 record %s: unrun has no attempt", r.Key)
		}
	default:
		return fmt.Errorf("judge v2 record %s: invalid state %q", r.Key, r.State)
	}
	return nil
}

// TallyV2 validates the records, checks exact completeness against expected (duplicates and
// foreign keys refused) and counts the states like pilot.Tally.
func TallyV2(expected []pilot.CellKey, recs []V2Record) (pilot.JudgeTally, error) {
	rows := make([]pilot.Row, len(recs))
	for i, r := range recs {
		if err := r.Validate(); err != nil {
			return pilot.JudgeTally{}, err
		}
		rows[i] = pilot.Row{Key: r.Key, State: r.State}
	}
	c, err := pilot.CheckCompleteness(expected, rows)
	if err != nil {
		return pilot.JudgeTally{}, err
	}
	t := pilot.JudgeTally{Scheduled: c.Expected, Unparsed: c.ByState[pilot.StateUnparsed], Failed: c.ByState[pilot.StateFailed],
		Unknown: c.ByState[pilot.StateUnknown], Unrun: c.ByState[pilot.StateUnrun], Stopped: c.ByState[pilot.StateBudgetStopped],
		Missing: c.ByState[pilot.StateMissing]}
	for _, r := range recs {
		if r.State == pilot.StateOk {
			t.Parsed++
			if r.Verdict == pilot.VerdictYes {
				t.Correct++
			}
		}
	}
	return t, nil
}
