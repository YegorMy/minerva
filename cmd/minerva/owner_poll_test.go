package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed/fake"
	"aluna/minerva/model"
)

type pollEmbedder struct {
	*fake.Embedder
	calls   int
	offline bool
}

func (e *pollEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	e.calls++
	if e.offline {
		return nil, model.Usage{}, errors.New("offline")
	}
	return e.Embedder.Embed(ctx, kind, texts)
}

func TestOwnerPollIndexesAppendAfterRestart(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	o := commandOptions{space: "owner", origin: "mac", claudeRoot: t.TempDir(), codexRoot: t.TempDir(), alunaRoot: t.TempDir(), embeddingConfig: "local"}
	put := func(root, file, records string) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(root, file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(records + "\n")
		if cerr := f.Close(); err != nil || cerr != nil {
			t.Fatal(err, cerr)
		}
	}
	put(o.alunaRoot, "harness.jsonl", `{"conversation_id":"harness","event_id":"e000001","turn_id":"t0001","role":"owner","kind":"message","time":"2026-11-19T19:28:00.000Z","text":"heron"}`)
	put(o.codexRoot, "main.jsonl", `{"type":"session_meta","payload":{"id":"codexmain"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":"juniper"}}`)
	put(o.claudeRoot, "main.jsonl", `{"type":"user","sessionId":"main","uuid":"a","message":{"role":"user","content":"hazel"}}`)
	put(o.claudeRoot, "agent-one.jsonl", `{"type":"user","sessionId":"child","uuid":"x","message":{"role":"user","content":"excluded"}}`)
	emb := &pollEmbedder{Embedder: fake.New()}
	openStore := func() *minerva.Service {
		t.Helper()
		s, err := minerva.Open(ctx, data, minerva.WithEmbedder(emb))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	svc := openStore()
	defer func() { svc.Close() }()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	active := func(kind model.GenerationKind) string {
		t.Helper()
		g, err := svc.ActiveEvidenceGeneration(ctx, auth, o.space, kind)
		if err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	routes := func(word string) []string {
		t.Helper()
		out, err := searchEvidence(ctx, svc, auth, model.SearchEvidenceRequest{SpaceID: o.space, Query: word, Strategy: model.StrategyHybridRRFV1}, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, hit := range out.Hits {
			for _, s := range hit.Spans {
				if s.Text == word {
					return hit.Routes
				}
			}
		}
		return nil
	}
	var logs bytes.Buffer
	poll := func() { pollOwner(ctx, svc, o, log.New(&logs, "", 0), nil) }
	poll()
	for _, word := range []string{"juniper", "hazel", "heron"} {
		found := routes(word)
		if !slices.Contains(found, "lexical") || !slices.Contains(found, "vector") {
			t.Fatalf("%s routes %v, %s", word, found, &logs)
		}
	}
	if r := routes("excluded"); len(r) != 0 {
		t.Fatal("subagent imported", r)
	}
	lex, vec := active(model.GenerationLexical), active(model.GenerationVector)
	put(o.codexRoot, "main.jsonl", `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"quartz"}}`)
	emb.offline = true
	poll()
	newLex := active(model.GenerationLexical)
	if lex == newLex || active(model.GenerationVector) != vec || !slices.Contains(routes("quartz"), "lexical") {
		t.Fatal("partial publication", logs.String())
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	svc = openStore()
	emb.offline = false
	poll()
	newVec := active(model.GenerationVector)
	if newVec == vec || active(model.GenerationLexical) != newLex || !slices.Contains(routes("quartz"), "vector") {
		t.Fatal("failed to catch up", logs.String())
	}
	before := emb.calls
	poll()
	if emb.calls != before || active(model.GenerationVector) != newVec || active(model.GenerationLexical) != newLex {
		t.Fatal("idle pass rebuilt an index", logs.String())
	}
}

func TestOwnerRepairsSocketWhilePollBlocked(t *testing.T) {
	e := newEvEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	poll := func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	}
	ticks := make(chan time.Time)
	tick := func() {
		t.Helper()
		select {
		case ticks <- time.Now():
		case <-ctx.Done():
			t.Fatal("missed tick")
		}
	}
	_, path := startTestOwner(t, e, ticks, poll)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("missed initial poll")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	o := commandOptions{timeout: time.Second}
	if err := runServe(ctx, io.NopCloser(strings.NewReader("")), io.Discard, e.data, o, nil); err == nil || !strings.Contains(err.Error(), "owner socket is unavailable") {
		t.Fatal("missing busy diagnostic", err)
	}
	checkRepair := func() {
		t.Helper()
		tick()
		tick() // the first tick has finished its socket check
		c, err := connectOwner(ctx, e.data, o)
		if err != nil || c == nil {
			t.Fatal("socket unavailable during poll", err)
		}
		c.Close()
	}
	checkRepair()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, "preserve")
	tick()
	tick()
	if body, err := os.ReadFile(path); err != nil || string(body) != "preserve" {
		t.Fatal("removed occupied path", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	replacement, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	replacement.SetUnlinkOnClose(false)
	defer replacement.Close()
	checkRepair()
}

func TestOwnerPollCoalescesWhileBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var workers sync.WaitGroup
		defer func() {
			cancel()
			workers.Wait()
		}()
		ran, release := make(chan struct{}, 16), make(chan struct{})
		wake := startOwnerPoll(ctx, &workers, func(ctx context.Context) {
			ran <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		<-ran
		for i := 0; i < 8; i++ {
			wake()
		}
		close(release)
		synctest.Wait() // All wake requests returned and the worker drained its queue.
		if n := len(ran); n != 1 {
			t.Fatalf("got %d follow-up passes, want one", n)
		}
	})
}

func TestOwnerPollLogsOnlyTransitions(t *testing.T) {
	var output bytes.Buffer
	report := pollInputLogger(log.New(&output, "", 0))
	report("input1", "completed", "current_stamp")
	report("input1", "deferred", "unclassified_header")
	report("input1", "deferred", "unclassified_header")
	report("input1", "catching_up", "chunk_limit")
	report("input1", "catching_up", "chunk_limit")
	report("input1", "completed", "caught_up")
	report("input1", "completed", "current_stamp")
	want := "input=input1 state=deferred reason=unclassified_header\ninput=input1 state=catching_up reason=chunk_limit\ninput=input1 state=completed reason=caught_up\n"
	if output.String() != want {
		t.Fatal(output.String())
	}
}
