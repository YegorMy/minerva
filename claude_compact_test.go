package minerva_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

func TestClaudeCompactImportPreservedDuplicateAndReplay(t *testing.T) {
	root, ctx := t.TempDir(), context.Background()
	message := func(id, parent, role, text string, second int) map[string]any {
		return map[string]any{"type": role, "uuid": id, "parentUuid": parent, "sessionId": "compact-test",
			"timestamp": fmt.Sprintf("2026-11-01T10:00:%02dZ", second), "message": map[string]any{"role": role, "content": text}}
	}
	u := message("u", "", "user", "original user", 0)
	a := message("a", "u", "assistant", "preserved answer", 1)
	boundary := map[string]any{"type": "system", "uuid": "compact", "sessionId": "compact-test", "parentUuid": nil,
		"subtype": "compact_boundary", "logicalParentUuid": "a", "compactMetadata": map[string]any{"preservedSegment": map[string]any{"headUuid": "a", "anchorUuid": "summary", "tailUuid": "a"}}}
	summary := message("summary", "compact", "user", "excluded compact summary", 2)
	summary["isCompactSummary"] = true
	last := message("last", "summary", "user", "after compact", 3)
	var data []byte
	for _, row := range []map[string]any{u, a, boundary, summary, a, last} {
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, append(b, '\n')...)
	}
	input := filepath.Join(root, "session.jsonl")
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(root, "data", "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(ctx, filepath.Join(root, "data"), blobs)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.New(repo, repo, blobs, claude.New())
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	auth := model.Auth{Principal: "owner", Owner: true, Writable: true}
	cid := app.ConversationID("sp", "claude", "synthetic", "claude:session:compact-test")
	var digest string
	for replay := 0; replay < 2; replay++ {
		receipt, err := svc.ImportPath(ctx, auth, "claude", "synthetic", "sp", input)
		if err != nil || receipt.Status != "completed" || replay == 1 && (receipt.Created != 0 || receipt.Revised != 0) {
			t.Fatal("import replay changed source", receipt, err)
		}
		m, status, err := repo.ReadManifest(ctx, auth, "sp", cid)
		if err != nil || status != model.ReadOK || len(m.Parts) != 3 {
			t.Fatal("preserved duplicate or compact gap", status, len(m.Parts), err)
		}
		var texts []string
		for i, p := range m.Parts {
			text, err := repo.ReadSlice(ctx, auth, model.WindowSlice{EventID: p.EventID, Role: m.Path[i].Role, EventRevision: p.Revision, PartIndex: p.PartIndex, End: p.TextBytes, PartSHA256: p.TextSHA256})
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, string(text))
		}
		if !reflect.DeepEqual(texts, []string{"original user", "preserved answer", "after compact"}) || replay == 1 && digest != m.SourceDigest {
			t.Fatal("history reordered, duplicated, or changed by replay", texts)
		}
		digest = m.SourceDigest

		request := model.MemoryStatusRequest{SpaceID: "sp", ConversationID: cid}
		observed, err := svc.MemoryStatus(ctx, auth, request)
		ref := func(native string) *model.SourceRef {
			return &model.SourceRef{EventID: app.EventID("sp", "claude", "synthetic", "claude:session:compact-test", "claude:event:"+native), Revision: 1}
		}
		want := model.MemoryStatus{ConversationID: cid, Scope: "branch", Leaf: ref("last"), Accuracy: "partial", Reason: "compact_boundary",
			Boundary: ref("compact"), Summary: ref("summary"), Preserved: &model.PreservedSegment{Head: ref("a"), Tail: ref("a"), Anchor: ref("summary")}}
		if err != nil || !reflect.DeepEqual(observed, want) {
			t.Fatalf("selected compact branch: %+v, want %+v (%v)", observed, want, err)
		}
		// This tip descends from u. Its sibling's compact must stay invisible.
		request.LeafID = ref("a").EventID
		observed, err = svc.MemoryStatus(ctx, auth, request)
		if err != nil || observed.Accuracy != "unknown" || observed.Reason != "no_marker" || observed.Summary != nil || observed.Boundary != nil {
			t.Fatalf("other branch inherited compact: %+v (%v)", observed, err)
		}
	}
}
