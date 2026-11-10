package anthropic

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
)

type stateKey struct{}

var (
	errTooLarge = errors.New("response exceeds the byte limit")
	errNoState  = errors.New("request does not belong to a Generate call")
	errSecond   = errors.New("a second request in one call is refused")
)

// callState is the transport-level record of one Generate call. It is carried in the request
// context so one shared client serves concurrent calls.
type callState struct {
	posts      atomic.Int64
	owned      bool        // the transport is ours, so a recorded dial failure is a proof
	dialFailed atomic.Bool // our dialer failed before any byte could be written
	connected  atomic.Bool // a connection was acquired: from here on the request may have left
	status     atomic.Int64
	mu         sync.Mutex
	raw        []byte
	rawErr     error
	tooLarge   bool
}

// countingTransport counts the requests of a call, records whether a connection was acquired,
// refuses replay, and reads a 2xx body itself under the byte limit so that the SDK never sees
// more than the limit and the raw bytes stay available for strict parsing.
type countingTransport struct {
	inner   http.RoundTripper
	maxResp int64
	owned   bool
}

func (t *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	st, _ := req.Context().Value(stateKey{}).(*callState)
	if st == nil {
		return nil, errNoState
	}
	st.owned = t.owned
	if st.posts.Add(1) > 1 {
		return nil, errSecond
	}
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { st.connected.Store(true) }}
	r := req.Clone(httptrace.WithClientTrace(req.Context(), trace))
	r.GetBody = nil // the transport must never be able to replay the body
	resp, err := t.inner.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	st.status.Store(int64(resp.StatusCode))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Only the status matters. The provider's error body is never read, kept or decoded.
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(nil))
		resp.ContentLength = 0
		return resp, nil
	}
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, t.maxResp+1))
	resp.Body.Close()
	st.mu.Lock()
	switch {
	case rerr != nil:
		st.rawErr = rerr
	case int64(len(data)) > t.maxResp:
		st.tooLarge = true
	default:
		st.raw = data
	}
	st.mu.Unlock()
	if rerr != nil {
		return nil, rerr
	}
	if int64(len(data)) > t.maxResp {
		return nil, errTooLarge
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.ContentLength = int64(len(data))
	return resp, nil
}
