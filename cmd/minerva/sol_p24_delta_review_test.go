package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/report"
)

func TestSolP24DeltaOtherConfigMustNotChangeJobDenominator(t *testing.T) {
	x := newE2E(t)
	first, err := x.run()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := readLimited(x.cfg, maxConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["segment_bytes"] = 1400
	raw, _ = json.Marshal(cfg)
	writeFile(t, x.cfg, string(raw))
	second, err := x.run()
	if exitCode(err) != 3 {
		t.Fatalf("second config expected held: %v %+v", err, second.Holes)
	}
	out, err := x.do("extract", "status", "--space", "a", "--job", first.Identities.JobID)
	var after report.Report
	oneJSON(t, out, &after)
	if err != nil || after.Scope.Windows != first.Scope.Windows || len(after.Holes) != 0 {
		t.Fatalf("other config rewrote old job denominator: before=%d after=%d status=%s holes=%+v err=%v", first.Scope.Windows, after.Scope.Windows, after.Status, after.Holes, err)
	}
}

func TestSolP24DeltaOtherConfigMustNotHidePriorInstall(t *testing.T) {
	x := newE2E(t)
	first, err := x.run()
	if err != nil {
		t.Fatal(err)
	}
	// A different job legitimately observes/cuts the same conversation under B.
	// Its installations are held by the static policy, while A stays installed.
	original, err := readLimited(x.cfg, maxConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(original, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["segment_bytes"] = 1400
	raw, _ := json.Marshal(cfg)
	writeFile(t, x.cfg, string(raw))
	if _, err := x.run(); exitCode(err) != 3 {
		t.Fatalf("config B expected held: %v", err)
	}
	beforeCalls := x.gen.count()
	writeFile(t, x.cfg, string(original))
	ctx := context.Background()
	blobs, err := blobfs.New(filepath.Join(x.data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, x.data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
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
	if err := st.FinishImport(ctx, cliAuth, run, "a", "completed", 0); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := x.run("--job", first.Identities.JobID)
	if x.gen.count() != beforeCalls {
		t.Fatalf("other config's observed plan hid prior installation from static pre-admission hold: extra_calls=%d exit=%d holes=%+v", x.gen.count()-beforeCalls, exitCode(err), after.Holes)
	}
}
