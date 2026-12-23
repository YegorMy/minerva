package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
)

func TestSurfaceCardsOnEmptyOwner(t *testing.T) {
	ctx := t.Context()
	data := t.TempDir()
	_, path := startTestOwner(t, &evEnv{data: data}, nil, nil)
	client, err := ownerclient.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	req := model.SurfaceCardsRequest{SpaceID: "owner", ConversationID: "conversation", Context: "unknown", Text: "Денису"}
	got, err := client.SurfaceCards(ctx, req)
	if err != nil || got.Cards == nil || len(got.Cards) != 0 {
		t.Fatalf("empty catalog: %+v, %v", got, err)
	}
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if _, err := client.SurfaceCards(expired, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired surface: %v", err)
	}
	req.Text = strings.Repeat("я", 2049)
	if _, err := client.SurfaceCards(ctx, req); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("oversize text: %v", err)
	}
	// Bypass client validation. A genuine input error from this owner must survive the wire.
	raw, err := ownersocket.Connect(ctx, path, nil)
	if err != nil || raw == nil {
		t.Fatalf("connect: %v", err)
	}
	defer raw.Close()
	res := raw.Call(ctx, "/read", ownersocket.Request{ID: 1, Method: "card.surface", Params: json.RawMessage(`{}`)}, nil)
	if res.Error != "invalid" {
		t.Fatalf("invalid request on supporting owner: %+v", res)
	}
}

func TestSurfaceCardsOnLegacyOwner(t *testing.T) {
	ctx := t.Context()
	data := t.TempDir()
	path, err := ownersocket.Path(data)
	if err != nil {
		t.Fatal(err)
	}
	l, err := listenOwner(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(path) })
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/ready" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var rpc ownersocket.Request
		if r.Method != http.MethodPost || r.URL.Path != "/read" || json.NewDecoder(r.Body).Decode(&rpc) != nil || rpc.Method != "card.surface" {
			http.NotFound(w, r)
			return
		}
		// The 030 dispatcher used this envelope for every unrecognized read.
		json.NewEncoder(w).Encode(ownersocket.Response{ID: rpc.ID, Error: "invalid"})
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(l) }()
	t.Cleanup(func() {
		server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	client, err := ownerclient.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	req := model.SurfaceCardsRequest{SpaceID: "owner", ConversationID: "conversation"}
	if _, err := client.SurfaceCards(ctx, req); !errors.Is(err, ownerclient.ErrUnknownOperation) {
		t.Fatalf("legacy owner: %v", err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SurfaceCards(ctx, req); !errors.Is(err, ownerclient.ErrUnavailable) {
		t.Fatalf("stopped owner: %v", err)
	}
}
