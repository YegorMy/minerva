package extract

import (
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/runner"
)

func TestMixedFailuresKeepBackoffOrdinalAcrossResume(t *testing.T) {
	http429 := 429
	ts := &artifact.TaskState{
		Started: []artifact.AttemptStarted{{AttemptID: "a1"}, {AttemptID: "a2"}, {AttemptID: "a3"}},
		Finished: map[string]artifact.AttemptFinished{
			"a1": {Status: runner.StatusFailed, ErrorCode: string(runner.CodeHTTPStatus), HTTPStatus: &http429},
			"a2": {Status: runner.StatusFailed, ErrorCode: string(runner.CodeSchemaViolation)},
			"a3": {Status: runner.StatusFailed, ErrorCode: string(runner.CodeHTTPStatus), HTTPStatus: &http429},
		},
	}
	e := &engine{o: Options{Backoff: []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second}}}
	// Uninterrupted runTask increments its wait ordinal after each backoff;
	// an intervening schema retry does not reset it.
	liveWaitOrdinal := 0
	var liveDelay time.Duration
	for _, a := range ts.Started {
		if _, backoff := classify(outcomeOf(ts.Finished[a.AttemptID])); backoff {
			liveDelay = e.backoff(liveWaitOrdinal)
			liveWaitOrdinal++
		}
	}
	resumedDelay := e.backoff(countBackoffs(ts) - 1)
	if resumedDelay != liveDelay {
		t.Fatalf("same 429/schema/429 history: uninterrupted delay=%v resumed delay=%v", liveDelay, resumedDelay)
	}
}
