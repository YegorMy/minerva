package extract

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/runner"
)

func TestSolResumeRepeatsNonRetryable400(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: func(int, string) runner.Completion { return httpFail(400, "invalid request") }}
	o := e.opts(be)
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	n := be.Calls()
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if be.Calls() != n {
		t.Fatalf("unchanged resume re-dispatched non-retryable tasks: calls %d -> %d", n, be.Calls())
	}
}

type solRoundTrip func(*http.Request) (*http.Response, error)

func (f solRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSolPriceKeyMustMatchSelectedModel(t *testing.T) {
	e := setup(t, nil)
	raw := strings.Replace(settingsJSON, `"model":"gpt-6-luna"`, `"model":"gpt-6.1-sol"`, 1)
	if err := os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	e.fz.RunnerSettings = fileRef(t, e.dir, "settings.json")
	e.writeFreeze(t) // settings hash is valid; only the price key is stale (Luna).
	calls := 0
	o := e.opts(nil) // exercise the production config/New path, not Backend injection.
	o.Concurrency = 1
	o.RunnerOptions.HTTPClient = &http.Client{Transport: solRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"model":"gpt-6.1-sol"`) {
			t.Errorf("unexpected request model")
		}
		body := `{"model":"gpt-6.1-sol","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"records\":[]}"}}],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}}`
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	_, err := Run(context.Background(), o)
	if calls != 0 {
		t.Fatalf("stale Luna price key dispatched %d Sol model calls; err=%v", calls, err)
	}
	if err == nil {
		t.Fatal("model/price mismatch accepted")
	}
}

func TestSolResumeMustVerifyAcceptedBundle(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: smart}
	o := e.opts(be)
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	st, err := artifact.ReadJournal(e.runDir)
	if err != nil {
		t.Fatal(err)
	}
	ts := st.Tasks[st.Order[0]]
	f := ts.Finished[ts.Accepted]
	if err := os.Remove(filepath.Join(e.runDir, f.Result.OutputRef)); err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), o)
	if err == nil {
		t.Fatalf("accepted output missing but resume succeeds: already_accepted=%d", rep.AlreadyAccepted)
	}
}

func TestSolSettlementIOErrorMustBeFatal(t *testing.T) {
	e := setup(t, nil)
	var injectErr error
	be := &fakeBackend{fn: func(n int, in string) runner.Completion {
		if n == 2 {
			p := filepath.Join(e.dir, "ledger.jsonl")
			injectErr = os.Rename(p, p+".saved")
			if injectErr == nil {
				injectErr = os.Mkdir(p, 0700)
			}
		}
		return smart(n, in)
	}}
	o := e.opts(be)
	o.Concurrency = 1
	rep, err := Run(context.Background(), o)
	if injectErr != nil {
		t.Fatal(injectErr)
	}
	if err == nil {
		t.Fatalf("ledger settlement cannot open file but run succeeds: ok=%d", rep.OK)
	}
}
