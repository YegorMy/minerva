package anthropic_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

const (
	poisonPrompt  = "POISON-PROMPT-7f3a91"
	poisonInstr   = "POISON-INSTRUCTIONS-52bc"
	poisonBody    = "POISON-RESPONSE-BODY-c0de"
	poisonExplain = "POISON-EXPLANATION-9911"
)

func capture(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	var lb bytes.Buffer
	log.SetOutput(&lb)
	var buf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); io.Copy(&buf, r) }()
	fn()
	w.Close()
	wg.Wait()
	os.Stdout, os.Stderr = oldOut, oldErr
	log.SetOutput(os.Stderr)
	return buf.String() + lb.String()
}

// A09: neither secrets nor prompt/response text reach diagnostics, errors, stdout, stderr or logs.
func TestPoisonedSecretPromptBodyNeverInDiagnostics(t *testing.T) {
	echo := func(status int) func(http.ResponseWriter, *http.Request, []byte) {
		return func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Request-Id", "req_"+poisonBody)
			reply(w, status, obj{"type": "error", "error": obj{"type": "authentication_error", "message": poisonBody + " " + r.Header.Get("Authorization") + " " + string(body)}})
		}
	}
	refusal := message("refusal", usage(10, 0, 0, 0), text(poisonBody))
	refusal["stop_details"] = obj{"type": "refusal", "category": "cyber", "explanation": poisonExplain}
	mismatched := message("end_turn", usage(10, 2, 0, 0), text(poisonBody))
	mismatched["model"] = "claude-other-5-5"
	cases := map[string]func(http.ResponseWriter, *http.Request, []byte){
		"401":           echo(401),
		"500":           echo(500),
		"refusal":       replier(200, refusal),
		"model changed": replier(200, mismatched),
		"bad json text": replier(200, message("end_turn", usage(10, 2, 0, 0), text(poisonBody))),
		"garbage": func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.WriteHeader(200)
			w.Write([]byte(poisonBody + string(body)))
		},
	}
	req := request()
	req.Input = poisonPrompt
	req.Instructions = poisonInstr
	for name, h := range cases {
		f := newFake(t, h)
		b := newBackend(t, f)
		var res runner.Result
		var runErr error
		out := capture(t, func() { res, runErr = runner.Run(t.Context(), b, req) })
		blob, _ := json.Marshal(res)
		all := string(blob) + out
		if runErr != nil {
			all += runErr.Error()
		}
		for _, secret := range []string{dummyKey, poisonPrompt, poisonInstr, poisonBody, poisonExplain, f.srv.URL, "127.0.0.1"} {
			if strings.Contains(all, secret) {
				t.Errorf("%s: %q leaked into the result or process output", name, secret)
			}
		}
	}
}

func TestTransportErrorDoesNotLeakKeyOrURL(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	})
	req := request()
	req.Input = poisonPrompt
	b := newBackend(t, f)
	c := b.Generate(t.Context(), req)
	blob, _ := json.Marshal(c)
	for _, secret := range []string{dummyKey, poisonPrompt, f.srv.URL, "127.0.0.1"} {
		if strings.Contains(string(blob), secret) {
			t.Fatalf("%q leaked: %s", secret, blob)
		}
	}
}
