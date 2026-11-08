package pilot

import (
	"fmt"
	"testing"
)

func TestJudgeStopsKeepHistory(t *testing.T) {
	k := CellKey{Case: "c", Representation: Raw}
	base := func(limit, att int, earlier []string, raw string, recv bool) JudgeRecord {
		refs := make([]string, att)
		for i := range refs {
			refs[i] = fmt.Sprintf("ref%d", i)
		}
		return JudgeRecord{Key: k, BlindID: "b", PromptID: PromptDefault, AttemptLimit: limit, Attempts: att, AttemptRefs: refs,
			EarlierResponses: earlier, FinalReceived: recv, RawResponse: raw}
	}
	ok := map[string]JudgeRecord{}
	r := base(3, 1, nil, "Maybe", true)
	r.State, r.StopReason = StateBudgetStopped, StopCallCap
	ok["cap stop keeps response"] = r
	r = base(1, 1, nil, "Maybe", true)
	r.State, r.Verdict = StateUnparsed, VerdictUnparsed
	ok["limit 1 exhausted"] = r
	r = base(3, 1, nil, "Maybe", true)
	r.State, r.Verdict, r.StopReason = StateUnparsed, VerdictUnparsed, StopCallCap
	ok["unparsed with stop reason"] = r
	r = base(3, 2, []string{"hm"}, "", false)
	r.State, r.Error = StateFailed, "boom"
	ok["failed after unparsed"] = r
	r = base(3, 0, nil, "", false)
	r.State, r.StopReason = StateBudgetStopped, StopBudget
	ok["stop before any call"] = r
	for n, rec := range ok {
		if err := rec.Validate(); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	bad := map[string]JudgeRecord{}
	r = base(3, 1, nil, "Maybe", true)
	r.State, r.Verdict = StateUnparsed, VerdictUnparsed
	bad["unparsed early without reason"] = r
	r = base(3, 3, []string{"a", "b"}, "c", true)
	r.State, r.StopReason = StateBudgetStopped, StopCallCap
	bad["stopped at the limit"] = r
	r = base(3, 1, nil, "Yes", true)
	r.State, r.Verdict, r.StopReason = StateOk, VerdictYes, StopCallCap
	bad["ok with stop"] = r
	r = base(3, 1, nil, "Maybe", true)
	r.State = StateBudgetStopped
	bad["stop without reason"] = r
	r = base(3, 1, nil, "Maybe", true)
	r.State, r.StopReason, r.AttemptRefs = StateBudgetStopped, StopCallCap, nil
	bad["missing journal ref"] = r
	r = base(4, 1, nil, "Maybe", true)
	r.State, r.Verdict = StateUnparsed, VerdictUnparsed
	bad["limit out of range"] = r
	for n, rec := range bad {
		if rec.Validate() == nil {
			t.Errorf("%s accepted", n)
		}
	}
	tl, err := Tally([]CellKey{k}, []JudgeRecord{ok["cap stop keeps response"]})
	if err != nil || tl.Stopped != 1 || tl.Correct != 0 || tl.Parsed != 0 {
		t.Fatalf("%+v %v", tl, err)
	}
}

func TestDevJudgeTelemetry(t *testing.T) {
	d := DevCheckMeasurement{Key: CellKey{Case: DevCaseID, Representation: Raw}, Stage: StageJudge, Attempt: 1,
		RequestSHA256: "r", LatencyMillis: 250, State: StateOk, Outcome: "parsed", Calls: 1}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	d.CostNano = 1
	if d.Validate() == nil {
		t.Error("USD on subscription judge accepted")
	}
	d.CostNano, d.Segment = 0, "s"
	if d.Validate() == nil {
		t.Error("segment on judge accepted")
	}
	a := DevCheckMeasurement{Key: d.Key, Stage: StageAnswer, Attempt: 1, RequestSHA256: "r", Calls: 1}
	if a.Validate() == nil {
		t.Error("judge telemetry on answer accepted")
	}
}

func TestJudgeParsedFinalNeverStopped(t *testing.T) {
	mk := func(raw string) JudgeRecord {
		return JudgeRecord{Key: CellKey{Case: "c", Representation: Raw}, BlindID: "b", PromptID: PromptDefault, AttemptLimit: 3,
			Attempts: 1, AttemptRefs: []string{"j"}, FinalReceived: true, RawResponse: raw}
	}
	for _, raw := range []string{"Yes", "No"} {
		r := mk(raw)
		r.State, r.StopReason = StateBudgetStopped, StopCallCap
		if r.Validate() == nil {
			t.Errorf("parsed %s accepted as stop", raw)
		}
	}
	for _, reason := range []string{StopTransport, StopUnknown} {
		r := mk("Maybe")
		r.State, r.Verdict, r.StopReason = StateUnparsed, VerdictUnparsed, reason
		if r.Validate() == nil {
			t.Errorf("received unparsed with %s accepted", reason)
		}
	}
	d := DevCheckMeasurement{Key: CellKey{Case: DevCaseID, Representation: Raw}, Stage: StageJudge, Attempt: 1, RequestSHA256: "r", Outcome: "parsed"}
	if d.Validate() == nil {
		t.Error("parsed with zero calls accepted")
	}
	d.Calls = 2
	if d.Validate() == nil {
		t.Error("two calls in one attempt accepted")
	}
	d.Outcome, d.Calls = "stopped", 1
	if d.Validate() == nil {
		t.Error("stop with a call accepted")
	}
	d.Calls = 0
	if err := d.Validate(); err != nil {
		t.Error(err)
	}
	d.Outcome, d.Calls = "unknown_outcome", 1
	if err := d.Validate(); err != nil {
		t.Error(err)
	}
}
