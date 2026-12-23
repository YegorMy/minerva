// Package ownersocket shares the local owner's HTTP transport between CLI and library clients.
package ownersocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"

	"github.com/YegorMy/minerva/model"
)

// Directory identity keeps the Unix address short even for deeply nested stores
// and gives relative and absolute paths to the same store the same endpoint.
func Path(data string) (string, error) {
	info, err := os.Lstat(data)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("invalid store directory")
	}
	stat := info.Sys().(*syscall.Stat_t)
	return filepath.Join("/tmp", fmt.Sprintf("minerva-%d", os.Getuid()), fmt.Sprintf("%x-%x.sock", stat.Dev, stat.Ino)), nil
}

func CheckDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errors.New("owner socket directory must be private")
	}
	return nil
}

type Request struct {
	Agent string `json:"agent,omitempty"` // set by the local MCP host, outside tool arguments
	// Areas limits the reader to these areas (see model.Auth.Areas). omitzero, not
	// omitempty: an empty set must reach the server, since it means "nothing".
	Areas  map[string]bool `json:"areas,omitzero"`
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type Response struct {
	ID        int64  `json:"id"`
	Result    any    `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`
	Detail    string `json:"detail,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
}

type Client struct {
	http   *http.Client
	config http.Header
	// Areas, when non-nil, is sent with every request.
	Areas map[string]bool
}

const CardSurfaceMethod = "card.surface"
const CardSurfaceHeader = "Minerva-Card-Surface"

func Locate(data string) (string, error) {
	path, err := Path(data)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err = os.Lstat(path); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if err := CheckDirectory(filepath.Dir(path)); err != nil {
		return "", err
	}
	return path, nil
}

func Connect(ctx context.Context, path string, config http.Header) (*Client, error) {
	dialer := &net.Dialer{}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dialer.DialContext(ctx, "unix", path) }}
	c := &Client{http: &http.Client{Transport: tr}, config: config}
	res, err := c.request(ctx, http.MethodGet, "/ready", nil, "")
	if err != nil {
		tr.CloseIdleConnections()
		if errors.Is(err, syscall.ECONNREFUSED) || os.IsNotExist(err) || errors.Is(err, syscall.ENOENT) {
			return nil, nil
		}
		return nil, errors.New("cannot connect to store owner")
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent || (config.Get("Minerva-Rerank") != "" && res.Header.Get("Minerva-Rerank") != config.Get("Minerva-Rerank")) {
		tr.CloseIdleConnections()
		return nil, errors.New("store owner configuration does not match this client")
	}
	return c, nil
}

func (c *Client) request(ctx context.Context, method, path string, body io.Reader, recallID string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://minerva"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header = c.config.Clone()
	if recallID != "" {
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		req.Header.Set(RecallHeader, recallID)
	}
	return c.http.Do(req)
}

func (c *Client) Close() { c.http.CloseIdleConnections() }
func (c *Client) Call(ctx context.Context, path string, req Request, result any) Response {
	fail := Response{ID: req.ID, Error: "failed"}
	if c.Areas != nil {
		req.Areas = c.Areas
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return fail
	}
	var id string
	if path == "/read" && req.Method == "evidence.search" {
		rawID, _ := ctx.Value(recallKey{}).(string)
		id = ValidRecallID(rawID)
	}
	res, err := c.request(ctx, http.MethodPost, path, bytes.NewReader(raw), id)
	surfaceRead := path == "/read" && req.Method == CardSurfaceMethod
	if err != nil {
		if ctx.Err() != nil {
			fail.Error = "canceled"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				fail.Error = "timeout"
			}
		} else if surfaceRead && (errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)) {
			fail.Error = "unavailable"
		}
		return fail
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusConflict {
		fail.Error = "conflict"
		return fail
	}
	if res.StatusCode != http.StatusOK {
		return fail
	}
	// Older owners silently select dense-only for auto; never return that as a product search.
	if (req.Method == "evidence.search" || req.Method == "memory.recall") && res.Header.Get("Minerva-Search") != string(model.StrategyRerankV1) {
		fail.Error = "incompatible_owner"
		return fail
	}
	out := Response{Result: result}
	dec := json.NewDecoder(res.Body)
	dec.UseNumber()
	if dec.Decode(&out) != nil || out.ID != req.ID {
		return fail
	}
	// Schema-030 owners return bare "invalid" for unknown read methods. A
	// surface-aware owner marks its response, including genuine input errors.
	if surfaceRead && out.Error == "invalid" && out.Detail == "" && res.Header.Get(CardSurfaceHeader) == "" {
		out.Error = "unknown_operation"
	}
	return out
}
