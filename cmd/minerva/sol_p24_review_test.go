package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

func TestSolP24AllRejectedMustRemainHole(t *testing.T) {
	x := newE2E(t)
	x.gen.hook = func(_ int, req runner.Request) runner.Result {
		r := e2eOK(req, runner.Cost{Source: runner.CostUnknown})
		var out extraction.ExtractionOutput
		if err := json.Unmarshal(r.Payload, &out); err != nil {
			t.Fatal(err)
		}
		out.Items[0].Evidence[0].Quote = "quote absent from synthetic source"
		r.Payload, _ = json.Marshal(out)
		return r
	}
	rep, err := x.run()
	if exitCode(err) != 3 || len(rep.Holes) != 4 {
		t.Fatalf("all rejected: exit=%d status=%s rejected=%d holes=%v", exitCode(err), rep.Status, rep.Counts.Items.Rejected, rep.Holes)
	}
}

func TestSolP24ChangedInstalledSourceMustNotDispatch(t *testing.T) {
	x := newE2E(t)
	rep, err := x.run()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b, err := blobfs.New(filepath.Join(x.data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, x.data, b)
	if err != nil {
		t.Fatal(err)
	}
	art := app.Artifact{ID: "art2", SpaceID: "a", Digest: sha256hex("d-art2"), Blob: sha256hex("s-a") + "/" + sha256hex("b-art2")}
	run, err := st.BeginImport(ctx, cliAuth, "a", "chatgpt", "o1", "append-2", []app.Artifact{art})
	if err != nil {
		t.Fatal(err)
	}
	ev := model.Event{ID: "a/e5", ConversationID: "c1", ExternalID: "x-e5", ParentID: "a/e4", Role: "user", Kind: "text", Ordinal: 5, Raw: []byte(`{}`), Locator: "l:e5", ArtifactID: "art2", Parts: []model.Part{{Kind: "text", Text: "A new fact arrived."}}}
	_, err = st.CommitBatch(ctx, cliAuth, run, "a", app.Batch{Conversations: []model.Conversation{{ID: "c1", SpaceID: "a", Provider: "chatgpt", Origin: "o1", ExternalID: "x-c1", Title: "t", ActiveLeafEventID: "a/e5"}}, Events: []model.Event{ev}})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.FinishImport(ctx, cliAuth, run, "a", "completed", 0); err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(x.data, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE extraction_jobs SET lease_expires_at='2000-01-01T00:00:00.000000000Z'")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	after, err := x.run("--job", rep.Identities.JobID)
	if x.gen.count() != 4 {
		t.Fatalf("static changed source dispatched %d extra calls, exit=%d holes=%+v", x.gen.count()-4, exitCode(err), after.Holes)
	}
}

func TestSolP24ResumeChecksBudgetConfigOverrides(t *testing.T) {
	x := newE2E(t)
	rep, err := x.run()
	if err != nil {
		t.Fatal(err)
	}
	// Neither MaxCallsPerWork nor MaxUnknownAttempts is part of ExtractionConfig.ID.
	raw, err := readLimited(x.cfg, maxConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err = json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["budget"].(map[string]any)["max_calls_per_work"] = 99
	cfg["budget"].(map[string]any)["max_unknown_attempts"] = 1
	raw, _ = json.Marshal(cfg)
	writeFile(t, x.cfg, string(raw))
	out, err := x.do("extract", "resume", "--space", "a", "--job", rep.Identities.JobID, "--config", x.cfg)
	if exitCode(err) != 2 {
		t.Fatalf("different explicit budget pins accepted: exit=%d %s", exitCode(err), out)
	}
}

func TestSolP24BudgetHolesHaveReasons(t *testing.T) {
	x := newE2E(t)
	rep, err := x.run("--max-calls", "1")
	if exitCode(err) != 3 || len(rep.Holes) != 3 {
		t.Fatalf("fixture: %v %+v", err, rep.Holes)
	}
	for _, h := range rep.Holes {
		if h.Reason != "budget_exhausted" {
			t.Fatalf("budget refusal lost from report: %+v", rep.Holes)
		}
	}
}
