package anthropic_test

import (
	"net/http"
	"testing"

	"github.com/YegorMy/minerva/runner/anthropic"
)

func TestSolDefaultTransportWrapperDoesNotPanic(t *testing.T) {
	old := http.DefaultTransport
	http.DefaultTransport = rtFunc(func(r *http.Request) (*http.Response, error) { return cannedOK(r), nil })
	t.Cleanup(func() { http.DefaultTransport = old })
	defer func() {
		if v := recover(); v != nil {
			t.Errorf("New panicked with valid global RoundTripper: %v", v)
		}
	}()
	_, _ = anthropic.New(anthropic.Options{Profile: testProfile("http://127.0.0.1:9"), APIKey: dummyKey})
}
