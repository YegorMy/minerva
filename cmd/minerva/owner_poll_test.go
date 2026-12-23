package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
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

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/model"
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
	now := time.Now()
	worker := &ownerPoller{Logger: log.New(&logs, "", 0)}
	poll := func() { worker.poll(ctx, svc, o, func() time.Time { return now }) }
	poll()
	for _, stage := range []string{"import_aluna index=none", "prepare index=lexical", "publish index=vector"} {
		if !strings.Contains(logs.String(), "poll stage="+stage) {
			t.Fatalf("missing %s: %s", stage, logs.String())
		}
	}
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
	now = now.Add(time.Minute)
	poll()
	page, err := svc.SearchSources(ctx, auth, model.SearchQuery{SpaceID: o.space, Text: "quartz"})
	if err != nil || len(page.Results) != 1 || active(model.GenerationVector) != vec || active(model.GenerationLexical) != lex {
		t.Fatal("append should be in source FTS before either index publishes", err, logs.String())
	}
	for i := 2; i < 5; i++ {
		now = now.Add(time.Minute)
		poll()
		if active(model.GenerationLexical) != lex || active(model.GenerationVector) != vec {
			t.Fatalf("published early at minute %d", i)
		}
	}
	emb.offline = true
	now = now.Add(time.Minute)
	poll()
	newLex := active(model.GenerationLexical)
	if lex == newLex || active(model.GenerationVector) != vec || !slices.Contains(routes("quartz"), "lexical") {
		t.Fatal("partial publication", logs.String())
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	svc = openStore()
	worker = &ownerPoller{Logger: worker.Logger}
	emb.offline = false
	poll()
	newVec := active(model.GenerationVector)
	if newVec == vec || active(model.GenerationLexical) != newLex || !slices.Contains(routes("quartz"), "vector") {
		t.Fatal("failed to catch up", logs.String())
	}
	before := emb.calls
	now = now.Add(5 * time.Minute)
	poll()
	if emb.calls != before || active(model.GenerationVector) != newVec || active(model.GenerationLexical) != newLex {
		t.Fatal("idle pass rebuilt an index", logs.String())
	}
	// A quiet store still gets a daily audit. A bad pin is reported and kept
	// available for inspection, without publishing a replacement.
	bad := strings.Repeat("0", 64)
	db, err := sql.Open("sqlite", filepath.Join(data, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE generations SET manifest_sha256=? WHERE id=?", bad, newVec); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	now = now.Add(24 * time.Hour)
	poll()
	current, err := svc.ActiveEvidenceGeneration(ctx, auth, o.space, model.GenerationVector)
	if err != nil || current.ID != newVec || current.ManifestSHA256 != bad || strings.Count(logs.String(), "stage=manifest_verify") != 2 || !strings.Contains(logs.String(), "match=false status=ERROR_manifest_mismatch") {
		t.Fatalf("daily verification: %v, %s", err, &logs)
	}

}

func TestOwnerEmptyPollAndRestartBeforePublication(t *testing.T) {
	ctx := t.Context()
	data := t.TempDir()
	o := commandOptions{space: "owner", origin: "mac", alunaRoot: t.TempDir()}
	svc, err := minerva.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { svc.Close() }()
	auth := model.Auth{Principal: "local-owner", Owner: true}
	active := func() error {
		_, err := svc.ActiveEvidenceGeneration(ctx, auth, o.space, model.GenerationLexical)
		return err
	}
	now := time.Now()
	logger := log.New(io.Discard, "", 0)
	worker := &ownerPoller{Logger: logger}
	poll := func() { worker.poll(ctx, svc, o, func() time.Time { return now }) }
	poll()
	if err := active(); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("empty space published", err)
	}
	path := filepath.Join(o.alunaRoot, "harness.jsonl")
	writeFile(t, path, `{"conversation_id":"harness","event_id":"e000001","turn_id":"t1","role":"owner","kind":"message","time":"2026-11-20T12:00:00Z","text":"willow"}`+"\n")
	now = now.Add(time.Minute)
	poll()
	if err := active(); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("published before restart", err)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reopened, err := minerva.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	svc = reopened
	worker = &ownerPoller{Logger: logger}
	poll()
	if err := active(); err != nil {
		t.Fatal("lost committed source after restart", err)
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
	// Replace the path in one step: the owner may still be checking it for the second tick.
	if err := os.Rename(writeFile(t, path+".file", "preserve"), path); err != nil {
		t.Fatal(err)
	}
	tick()
	tick()
	if body, err := os.ReadFile(path); err != nil || string(body) != "preserve" {
		t.Fatal("removed occupied path", err)
	}
	replacement, err := net.ListenUnix("unix", &net.UnixAddr{Name: path + ".next", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	replacement.SetUnlinkOnClose(false)
	defer replacement.Close()
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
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

func TestOwnerPollAlunaOutOfTurnCatchup(t *testing.T) {
	ctx := t.Context()
	svc, err := minerva.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	o := commandOptions{space: "owner", origin: "mac", alunaRoot: t.TempDir(), progress: "never"}
	var logs bytes.Buffer
	worker := &ownerPoller{Logger: log.New(&logs, "", 0)}
	poll := func() { worker.poll(ctx, svc, o, time.Now) }

	const stamp = "2026-11-20T08:18:31.914Z"
	const id = "private-fixture"
	row := func(n int, role, kind, turn string) string {
		return fmt.Sprintf(`{"conversation_id":"%s","event_id":"e%06d","time":"%s","role":"%s","kind":"%s","turn_id":"%s","text":"fixture %d"}`+"\n", id, n, stamp, role, kind, turn, n)
	}
	file := filepath.Join(o.alunaRoot, id+".jsonl")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var journal strings.Builder
	for n := 1; n <= 209; n++ {
		journal.WriteString(row(n, "system", "notice", ""))
	}
	write(journal.String())
	poll()
	logs.Reset()

	// An owner message starts a turn. Reject the entire append and report
	// the same bad row only once, even with progress output disabled.
	write(journal.String() + row(210, "tool", "result", "") + row(211, "owner", "message", ""))
	poll()
	poll()
	if got := logs.String(); got != "aluna poll: failed code=missing_turn line=211\n" {
		t.Fatal(got)
	}

	// Replace only the rejected fixture suffix. The saved cursor is still
	// at 209, just as before the original out-of-turn messages.
	for n := 210; n <= 473; n++ {
		switch n {
		case 220, 407:
			journal.WriteString(row(n, "aluna", "message", ""))
		case 473:
			journal.WriteString(row(n, "owner", "message", "t0002"))
		default:
			journal.WriteString(row(n, "system", "notice", ""))
		}
	}
	write(journal.String())
	logs.Reset()
	poll()
	if got := logs.String(); got != "aluna poll: recovered, created=264 revised=0 warnings=0\n" {
		t.Fatal(got)
	}
	auth := model.Auth{Principal: "local-owner", Owner: true}
	for _, n := range []int{220, 407, 473} {
		key := model.LookupKey{Space: o.space, Provider: "aluna", Origin: o.origin, ConversationExternalID: aluna.SessionKey(id), EventExternalID: fmt.Sprintf("e%06d", n)}
		ref, err := svc.LookupCurrent(ctx, auth, key)
		if err != nil {
			t.Fatal(err)
		}
		e, err := svc.OpenSource(ctx, auth, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
		wantRole := "assistant"
		if n == 473 {
			wantRole = "user"
		}
		if err != nil || e.ExternalID != key.EventExternalID || e.Role != wantRole || e.OccurredAt == nil || e.OccurredAt.Format(time.RFC3339Nano) != stamp || len(e.Parts) != 1 || e.Parts[0].Text != fmt.Sprintf("fixture %d", n) {
			t.Fatalf("unexpected imported event %d: %+v, %v", n, e, err)
		}
	}
	logs.Reset()
	poll()
	if logs.Len() != 0 {
		t.Fatal("repeated recovery", logs.String())
	}
}
