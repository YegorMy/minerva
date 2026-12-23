package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func startTestOwner(t testing.TB, e *evEnv, ticks <-chan time.Time, poll func(context.Context), opts ...minerva.Option) (*minerva.Service, string) {
	t.Helper()
	return startTestOwnerLogging(t, e, ticks, poll, log.New(io.Discard, "", 0), opts...)
}

func startTestOwnerLogging(t testing.TB, e *evEnv, ticks <-chan time.Time, poll func(context.Context), logger *log.Logger, opts ...minerva.Option) (*minerva.Service, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	svc, err := minerva.Open(ctx, e.data, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Error(err)
		}
	})
	path, err := ownersocket.Path(e.data)
	if err != nil {
		t.Fatal(err)
	}
	l, err := listenOwner(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- serveOwner(ctx, l, svc, nil, commandOptions{timeout: time.Minute}, ticks, poll, logger)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return svc, path
}

func TestStoreOwnerServesReadersDuringImport(t *testing.T) {
	e := newEvEnv(t)
	ctx := context.Background()
	svc, path := startTestOwner(t, e, nil, nil)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	var err error
	o := commandOptions{timeout: 3 * time.Second}
	if err := runOwner(ctx, e.data, o, nil, io.Discard); err == nil {
		t.Fatal("second owner opened the store")
	}
	clients := make([]*ownerClient, 2)
	for i := range clients {
		clients[i], err = connectOwner(ctx, e.data, o)
		if err != nil || clients[i] == nil {
			t.Fatal("owner unavailable", err)
		}
		defer clients[i].Close()
	}
	different := o
	different.projectMapPath = e.config("{}")
	if c, err := connectOwner(ctx, e.data, different); err == nil || c != nil {
		t.Fatal("accepted a different explicit project map")
	}
	req := readRequest{ID: 1, Method: "source.search", Params: json.RawMessage(`{"space_id":"personal","text":"flamingo"}`)}
	matches := func(c *ownerClient) int {
		t.Helper()
		res := c.read(ctx, req)
		if res.Error != "" {
			t.Fatal(res)
		}
		return len(res.Result.(map[string]any)["results"].([]any))
	}
	for _, c := range clients {
		if n := matches(c); n != 0 {
			t.Fatal(n)
		}
	}
	newPath := filepath.Join(e.dir, "new")
	if err := os.Mkdir(newPath, 0700); err != nil {
		t.Fatal(err)
	}
	newChat := strings.ReplaceAll(strings.ReplaceAll(evConv, "conv-ev", "another"), "зимородок", "flamingo")
	if err := os.WriteFile(filepath.Join(newPath, "conversations.json"), []byte(newChat), 0600); err != nil {
		t.Fatal(err)
	}
	during := make(chan readResponse, 1)
	go func() { during <- clients[0].read(ctx, req) }()
	if _, err := svc.ImportPath(ctx, model.Auth{Principal: "local-owner", Owner: true, Writable: true}, "chatgpt", "other", "personal", newPath); err != nil {
		t.Fatal(err)
	}
	if res := <-during; res.Error != "" {
		t.Fatal(res)
	}
	for _, c := range clients {
		if n := matches(c); n != 1 {
			t.Fatal(n)
		}
	}
	var input, output bytes.Buffer
	if err := encode(&input, req); err != nil {
		t.Fatal(err)
	}
	if err := runServe(ctx, io.NopCloser(&input), &output, e.data, o, nil); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&output)
	var ready map[string]string
	var res readResponse
	if dec.Decode(&ready) != nil || ready["ready"] != "minerva-read/1" || dec.Decode(&res) != nil || res.ID != 1 || res.Error != "" {
		t.Fatal(ready, res)
	}
}

func TestStoreOwnerRestartWithStaleSocket(t *testing.T) {
	e := newEvEnv(t)
	path, err := ownersocket.Path(e.data)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := listenOwner(path)
	if err != nil {
		t.Fatal(err)
	}
	stale.Close()
	o := commandOptions{timeout: time.Second}
	var wire bytes.Buffer
	if err := runServe(context.Background(), io.NopCloser(strings.NewReader("")), &wire, e.data, o, nil); err != nil {
		t.Fatal("idle read after crash", err)
	}
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runOwner(ctx, e.data, o, nil, io.Discard) }()
		deadline := time.Now().Add(4 * time.Second)
		for {
			c, err := connectOwner(ctx, e.data, o)
			if err == nil && c != nil {
				c.Close()
				break
			}
			select {
			case err := <-done:
				cancel()
				t.Fatal("early owner exit", err)
			default:
			}
			if time.Now().After(deadline) {
				cancel()
				<-done
				t.Fatal("owner did not become ready", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("owner did not stop")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("stale socket on clean shutdown", err)
		}
	}
	writer, err := minerva.Open(context.Background(), e.data)
	if err != nil {
		t.Fatal("owner did not release flock", err)
	}
	writer.Close()
}

func TestStoreOwnerCancelsDisconnectedRead(t *testing.T) {
	e := newEvEnv(t)
	ctx := context.Background()
	began, finished := make(chan struct{}), make(chan struct{})
	startTestOwner(t, e, nil, nil, minerva.WithPolicyGate(policy.GateFunc(func(ctx context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead {
			close(began)
			<-ctx.Done()
			close(finished)
			return ctx.Err()
		}
		return nil
	})))
	c, err := connectOwner(ctx, e.data, commandOptions{timeout: time.Second})
	if err != nil || c == nil {
		t.Fatal(err)
	}
	defer c.Close()
	read, cancel := context.WithCancel(ctx)
	defer cancel()
	answer := make(chan readResponse, 1)
	go func() {
		answer <- c.read(read, readRequest{ID: 1, Method: "source.search", Params: json.RawMessage(`{"space_id":"personal","text":"зимородок"}`)})
	}()
	select {
	case <-began:
	case <-time.After(3 * time.Second):
		t.Fatal("read did not start")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("disconnected reader remained active")
	}
	if res := <-answer; res.ID != 1 || res.Error != "canceled" {
		t.Fatal(res)
	}
}
