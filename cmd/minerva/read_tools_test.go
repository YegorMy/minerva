package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func toolRequest(t *testing.T, dir string, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(dir, "request-*.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(b); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

func storeBytes(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[strings.TrimPrefix(path, dir)] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A synthetic real-store canary covers the exact JSON contract used by the Python tools.
func TestReadToolsCanary(t *testing.T) {
	e := newEvEnv(t)
	ctx := context.Background()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	var calls atomic.Int64
	server := embedServer(t, &calls)
	cfgPath := e.config(localCfg(server.URL))
	emb, err := loadEmbedder(cfgPath, false, "build")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.Open(ctx, e.data, minerva.WithEmbedder(emb))
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.SearchSources(ctx, auth, model.SearchQuery{SpaceID: "personal", Text: "зимородок", Limit: 1})
	if err != nil || len(page.Results) != 1 {
		t.Fatalf("search %+v %v", page, err)
	}
	event, err := svc.OpenSource(ctx, auth, page.Results[0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	span := model.SpanRef{EventID: event.ID, Revision: event.Revision, PartIndex: 0, End: len(event.Parts[0].Text)}
	occurred := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	receipt, err := svc.Remember(ctx, auth, model.BeliefWrite{SpaceID: "personal", RequestID: "read-canary", Statement: "kingfisher river preference", RecordKind: model.RecordFact, Attribution: model.AttributionUser, Basis: model.BasisReported, Status: model.StatusActive, Evidence: []model.EvidenceRef{{Span: &span}}, OccurredAt: &occurred, OccurredAtPrecision: model.PrecisionDay})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []model.GenerationKind{model.GenerationBeliefLexical, model.GenerationBeliefVector} {
		if _, err = svc.BuildBeliefIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	before := storeBytes(t, e.data)
	req := toolRequest(t, e.dir, model.RecallRequest{SpaceID: "personal", Strategy: model.StrategyDenseOnlyV1, Queries: []string{"kingfisher"}, MaxItems: 8, MaxTokens: 16384})
	raw, stderr, err := e.run("memory", "recall", "--request", req, "--embedding-config", cfgPath)
	if err != nil || stderr != "" {
		t.Fatalf("recall %v %s", err, stderr)
	}
	t.Logf("recall JSON: %s", raw)
	var recall struct {
		Result  model.RecallResult `json:"result"`
		Elapsed int64              `json:"elapsed_ms"`
	}
	if err = json.Unmarshal([]byte(raw), &recall); err != nil {
		t.Fatal(err)
	}
	if len(recall.Result.Items) != 1 || recall.Result.Items[0].Ref != receipt.Ref || recall.Result.Items[0].OccurredAtPrecision != model.PrecisionDay || !recall.Result.Items[0].OccurredAt.Equal(occurred) || recall.Elapsed < 0 {
		t.Fatalf("recall %s", raw)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected one build and one query embedding, got %d", calls.Load())
	}
	req = toolRequest(t, e.dir, model.EvidenceRequest{Ref: receipt.Ref, MaxItems: 20, MaxBytes: 16384, MaxDepth: 8})
	raw, stderr, err = e.run("memory", "evidence", "--request", req)
	if err != nil || stderr != "" {
		t.Fatalf("evidence %v %s", err, stderr)
	}
	t.Logf("evidence JSON: %s", raw)
	var evidence struct {
		Result  model.EvidenceResult `json:"result"`
		Elapsed int64                `json:"elapsed_ms"`
	}
	if err = json.Unmarshal([]byte(raw), &evidence); err != nil {
		t.Fatal(err)
	}
	if len(evidence.Result.Items) != 1 || *evidence.Result.Items[0].Span != span || evidence.Result.Items[0].Quote != event.Parts[0].Text || !evidence.Result.Items[0].OccurredAt.Equal(*event.OccurredAt) {
		t.Fatalf("evidence %s", raw)
	}
	req = toolRequest(t, e.dir, span)
	raw, stderr, err = e.run("evidence", "open", "--request", req)
	if err != nil || stderr != "" {
		t.Fatalf("open %v %s", err, stderr)
	}
	t.Logf("open JSON: %s", raw)
	var quote struct {
		Result  model.SpanQuote `json:"result"`
		Elapsed int64           `json:"elapsed_ms"`
	}
	if err = json.Unmarshal([]byte(raw), &quote); err != nil {
		t.Fatal(err)
	}
	if quote.Result.Ref != span || quote.Result.Text != event.Parts[0].Text || quote.Result.ConversationID != event.ConversationID || quote.Result.ContextID == "" || !quote.Result.OccurredAt.Equal(*event.OccurredAt) {
		t.Fatalf("quote %s", raw)
	}
	if after := storeBytes(t, e.data); !reflect.DeepEqual(before, after) {
		t.Fatalf("store files changed: before %v after %v", before, after)
	}
	// Completed deletion remains authoritative through all three read verbs.
	svc, err = minerva.Open(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.DeleteArtifact(ctx, auth, event.ArtifactID); err != nil {
		t.Fatal(err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	raw, stderr, err = e.run("evidence", "open", "--request", req)
	if !errors.Is(err, model.ErrDeleted) || raw != "" || stderr != "" {
		t.Fatalf("deleted open %q %q %v", raw, stderr, err)
	}
	req = toolRequest(t, e.dir, model.EvidenceRequest{Ref: receipt.Ref})
	raw, _, err = e.run("memory", "evidence", "--request", req)
	if err == nil && strings.Contains(raw, event.Parts[0].Text) {
		t.Fatal("deleted evidence leaked")
	}
	req = toolRequest(t, e.dir, model.RecallRequest{SpaceID: "personal", Strategy: model.StrategyDenseOnlyV1, Queries: []string{"kingfisher"}})
	raw, _, err = e.run("memory", "recall", "--request", req, "--embedding-config", cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal([]byte(raw), &recall) != nil || len(recall.Result.Items) != 0 {
		t.Fatalf("deleted belief recalled: %s", raw)
	}
}

func TestReadToolRefusalsDoNotChangeStore(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"memory recall", `{"space_id":"x","queries":["PRIVATE"],"mode":"PRIVATE"}`},
		{"memory evidence", `{"ref":{"kind":"PRIVATE","id":"b","revision":1}}`},
		{"evidence open", `{"event_id":"PRIVATE","revision":1,"utf8_end":0}`},
		{"memory recall", `{"space_id":"x","queries":["PRIVATE"],"unknown":"PRIVATE"}`},
		{"memory recall", `{} {"secret":"PRIVATE"}`},
	} {
		t.Run(tc.name+tc.body, func(t *testing.T) {
			dir := t.TempDir()
			data := filepath.Join(dir, "missing")
			req := filepath.Join(dir, "req.json")
			if err := os.WriteFile(req, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"--data", data}, strings.Fields(tc.name)...)
			args = append(args, "--request", req)
			var out, stderr bytes.Buffer
			err := execute(args, &out, &stderr)
			if err == nil || strings.Contains(err.Error()+stderr.String(), "PRIVATE") || out.Len() != 0 {
				t.Fatalf("unsafe error %v %q %q", err, stderr.String(), out.String())
			}
			if _, err = os.Stat(data); !os.IsNotExist(err) {
				t.Fatalf("created store %v", err)
			}
		})
	}
	e := newEvEnv(t)
	req := toolRequest(t, e.dir, model.SpanRef{EventID: "synthetic", Revision: 1, End: 1})
	// A pending journal record is not replayed by a content read.
	journal := filepath.Join(e.data, "deletions.jsonl")
	if err := os.WriteFile(journal, []byte("{\"artifact_id\":\"pending\",\"space_id\":\"personal\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before := storeBytes(t, e.data)
	raw, _, err := e.run("evidence", "open", "--request", req)
	if !errors.Is(err, model.ErrInvalid) || raw != "" {
		t.Fatalf("pending deletion %q %v", raw, err)
	}
	if after := storeBytes(t, e.data); !reflect.DeepEqual(before, after) {
		t.Fatal("pending policy was mutated")
	}
	// An old schema is refused without migration.
	if err = os.WriteFile(journal, nil, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(e.data, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	before = storeBytes(t, e.data)
	raw, _, err = e.run("evidence", "open", "--request", req)
	if !errors.Is(err, model.ErrInvalid) || raw != "" {
		t.Fatalf("old schema %q %v", raw, err)
	}
	if after := storeBytes(t, e.data); !reflect.DeepEqual(before, after) {
		t.Fatal("old schema was mutated")
	}
}

func TestReadOnlyPinsIdleStoreAndRejectsWrites(t *testing.T) {
	e := newEvEnv(t)
	ctx := context.Background()
	svc, err := minerva.Open(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	if ro, err := minerva.OpenReadOnly(ctx, e.data); !errors.Is(err, model.ErrConflict) {
		if ro != nil {
			ro.Close()
		}
		t.Fatalf("live writer %v", err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	before := storeBytes(t, e.data)
	ro, err := minerva.OpenReadOnly(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	if writer, err := minerva.Open(ctx, e.data); err == nil {
		writer.Close()
		t.Fatal("writer opened during read")
	}
	_, err = ro.Remember(ctx, model.Auth{Principal: "local-owner", Owner: true, Writable: true}, model.BeliefWrite{SpaceID: "personal", RequestID: "denied", Statement: "must not install", RecordKind: model.RecordFact, Basis: model.BasisUnsupported, Status: model.StatusActive})
	if err == nil {
		t.Fatal("read-only store accepted a write")
	}
	if err = ro.Close(); err != nil {
		t.Fatal(err)
	}
	if after := storeBytes(t, e.data); !reflect.DeepEqual(before, after) {
		t.Fatal("read-only write changed files")
	}
	// Never ignore committed WAL content by reading the checkpoint alone.
	if err = os.WriteFile(filepath.Join(e.data, "minerva.db-wal"), []byte("synthetic pending WAL"), 0600); err != nil {
		t.Fatal(err)
	}
	before = storeBytes(t, e.data)
	if ro, err := minerva.OpenReadOnly(ctx, e.data); !errors.Is(err, model.ErrConflict) {
		if ro != nil {
			ro.Close()
		}
		t.Fatalf("pending WAL %v", err)
	}
	if after := storeBytes(t, e.data); !reflect.DeepEqual(before, after) {
		t.Fatal("pending WAL changed")
	}
}

func TestReadToolsMissingStore(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "missing")
	for _, tc := range []struct {
		name    string
		request any
	}{
		{"memory recall", model.RecallRequest{SpaceID: "personal", Queries: []string{"synthetic"}}},
		{"memory evidence", model.EvidenceRequest{Ref: model.MemoryRef{Kind: model.RefBelief, ID: "b", Revision: 1}}},
		{"evidence open", model.SpanRef{EventID: "e", Revision: 1, End: 1}},
	} {
		args := append([]string{"--data", data}, strings.Fields(tc.name)...)
		args = append(args, "--request", toolRequest(t, dir, tc.request))
		var out, stderr bytes.Buffer
		if err := execute(args, &out, &stderr); !errors.Is(err, model.ErrInvalid) || out.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("missing store %v %q %q", err, out.String(), stderr.String())
		}
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatalf("created store %v", err)
	}
}
