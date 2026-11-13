package hivedocs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"aluna/minerva/internal/app"
	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/storage"
)

func TestRepairLegacyPathsPreservesEvidenceAndReplays(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws := filepath.Join(dir, ".hive-workspace")
	path := filepath.Join(ws, "PLAN.md")
	write(t, path, "synthetic preamble\n# Synthetic section\nsynthetic body\n")
	docs, _, err := collect([]string{ws}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "store")
	if _, err = importDocs(ctx, data, "sp", docs); err != nil {
		t.Fatal(err)
	}
	blobs, _ := blobfs.New(filepath.Join(data, "blobs"))
	repo, err := sqlite.Open(ctx, data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	cid := app.ConversationID("sp", "hivedocs", "hivedocs", path)
	conv, err := repo.OpenConversation(ctx, auth, cid)
	if err != nil {
		t.Fatal(err)
	}
	var original []model.Event
	for _, key := range []string{"s0000", "s0001"} {
		e, err := repo.OpenEvent(ctx, auth, model.SourceRef{EventID: app.EventID("sp", "hivedocs", "hivedocs", path, key)})
		if err != nil {
			t.Fatal(err)
		}
		original = append(original, e)
	}
	// Reproduce exactly the old emitter's missing links through canonical imports.
	legacy := append([]model.Event(nil), original...)
	for i := range legacy {
		legacy[i].ParentID = ""
	}
	conv.ActiveLeafEventID = ""
	run, err := repo.BeginImport(ctx, auth, "sp", "hivedocs", "hivedocs", "synthetic-legacy", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitBatch(ctx, auth, run, "sp", storage.Batch{Conversations: []model.Conversation{conv}, Events: legacy}); err != nil {
		t.Fatal(err)
	}
	if err = repo.FinishImport(ctx, auth, run, "sp", "completed", 0); err != nil {
		t.Fatal(err)
	}
	_, status, err := repo.ReadManifest(ctx, auth, "sp", cid)
	if err != nil || status != model.ReadUnavailable {
		t.Fatalf("legacy status %s %v", status, err)
	}
	repo.Close()
	r, err := repairPaths(ctx, data, "sp")
	if err != nil || r.Repaired != 1 || len(r.Skipped) != 0 {
		t.Fatalf("repair %+v %v", r, err)
	}
	r, err = repairPaths(ctx, data, "sp")
	if err != nil || r.Repaired != 0 || r.Unchanged != 1 || r.RunID != "" {
		t.Fatalf("replay %+v %v", r, err)
	}
	repo, err = sqlite.Open(ctx, data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	m, status, err := repo.ReadManifest(ctx, auth, "sp", cid)
	if err != nil || status != model.ReadOK || len(m.Path) != 2 {
		t.Fatalf("repaired path nodes=%d status=%s err=%v", len(m.Path), status, err)
	}
	for _, old := range original {
		e, err := repo.OpenEvent(ctx, auth, model.SourceRef{EventID: old.ID})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(e.Parts, old.Parts) || !reflect.DeepEqual(e.Raw, old.Raw) || !reflect.DeepEqual(e.SourceTime, old.SourceTime) || !reflect.DeepEqual(e.OccurredAt, old.OccurredAt) {
			t.Fatal("repair changed evidence")
		}
	}
}

func TestDocumentChainRejectsMissingOrMixedSections(t *testing.T) {
	now := time.Now().UTC()
	h := sha256.Sum256([]byte("synthetic document"))
	a := storage.Artifact{ID: "artifact", Size: 18, Digest: hex.EncodeToString(h[:])}
	raw, _ := json.Marshal(eventRaw{ByteStart: 0, ByteEnd: 18})
	e := model.Event{ID: "event", Role: "other", Kind: "document", ArtifactID: a.ID, OccurredAt: &now, Parts: []model.Part{{Kind: "text", Text: "synthetic document"}}, Raw: raw}
	if _, ok := documentChain([]model.Event{e}, a); !ok {
		t.Fatal("valid document rejected")
	}
	for _, bad := range []model.Event{func() model.Event { x := e; x.ArtifactID = "different"; return x }(), func() model.Event { x := e; x.Raw = []byte(`{"byte_start":1,"byte_end":19}`); return x }(), func() model.Event {
		x := e
		x.Parts = []model.Part{{Kind: "text", Text: "changed document!!"}}
		return x
	}()} {
		if _, ok := documentChain([]model.Event{bad}, a); ok {
			t.Fatal("invalid document accepted")
		}
	}
}
