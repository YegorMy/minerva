package judge_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/runner"
)

var t0 = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

var profileBytes = []byte(`{"profile":"haiku"}`) // the bytes behind newWorld's judge identity

func fakeProfile() runner.Profile {
	return runner.Profile{Kind: "claude-cli", Model: "haiku", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModePrompt,
		SchemaFraming: runner.SchemaFramingVersion, AdapterVersion: "fake/1"}
}

// fakeJudge is the fake judge generator: it never leaves the process.
type fakeJudge struct {
	mu       sync.Mutex
	calls    int
	byBlind  map[string]int
	inputs   []string
	cur, max int
	deadline []time.Duration
	hold     time.Duration
	respond  func(blind string, n int) runner.Completion // n = call number for this blind id, from 1
}

func newFakeJudge() *fakeJudge { return &fakeJudge{byBlind: map[string]int{}} }

func (f *fakeJudge) Profile() runner.Profile { return fakeProfile() }

func verdictJSON(v string) []byte {
	b, _ := json.Marshal(map[string]string{"explanation": "synthetic", "verdict": v})
	return b
}

func okUsage() runner.Usage {
	one, in, out := int64(1), int64(700), int64(40)
	return runner.Usage{AdapterAttempts: 1, ProviderRequests: &one, InputTokens: &in, OutputTokens: &out}
}

func blindOf(input string) string {
	var m struct {
		Blind string `json:"blind_id"`
	}
	_ = json.Unmarshal([]byte(input), &m)
	return m.Blind
}

func (f *fakeJudge) Generate(ctx context.Context, req runner.Request) runner.Completion {
	b := blindOf(req.Input)
	f.mu.Lock()
	f.calls++
	f.byBlind[b]++
	n := f.byBlind[b]
	f.inputs = append(f.inputs, req.Input)
	if dl, ok := ctx.Deadline(); ok {
		f.deadline = append(f.deadline, time.Until(dl))
	}
	f.cur++
	if f.cur > f.max {
		f.max = f.cur
	}
	respond, hold := f.respond, f.hold
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.cur--; f.mu.Unlock() }()
	if hold > 0 {
		time.Sleep(hold)
	}
	if respond != nil {
		return respond(b, n)
	}
	return runner.Completion{Status: runner.StatusOK, Content: verdictJSON("yes"), Usage: okUsage()}
}

func (f *fakeJudge) callCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func raw(s string) runner.Completion {
	return runner.Completion{Status: runner.StatusOK, Content: []byte(s), Usage: okUsage()}
}

func failed(code runner.ErrorCode) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: code, Usage: okUsage()}
}

func opts(t testing.TB) judge.RunOptions {
	t.Helper()
	return judge.RunOptions{ProfileBytes: profileBytes, LedgerPath: t.TempDir() + "/ledger.jsonl", Owner: "test", Now: func() time.Time { return t0 }, Sleep: func(time.Duration) {}}
}

func stateCounts(t testing.TB, outs []judge.Outcome) map[judge.OutcomeState]int {
	t.Helper()
	m := map[judge.OutcomeState]int{}
	for _, o := range outs {
		m[o.State]++
	}
	return m
}

func hasText(s string, words ...string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

var _ = rundb.BillingSubscription
