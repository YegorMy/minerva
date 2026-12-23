package g3

// G3 source projection CLI: synthetic data only, no network, no model.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

func cliSnapshot(t *testing.T, dir string) (path, sum string) {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(dir, "build")
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(ctx, root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	owner := model.Auth{Principal: "fx", Owner: true}
	for _, c := range []string{"c1", "c2", "c3"} {
		run, err := s.BeginImport(ctx, owner, "sp", "chatgpt", "o", "fp"+c, []app.Artifact{{ID: "art-" + c, SpaceID: "sp", Digest: "d", Size: 1, Blob: "BLOB/" + c}})
		if err != nil {
			t.Fatal(err)
		}
		evs := []model.Event{
			{ID: c + "/1", ConversationID: c, ExternalID: "x1", Role: "user", Kind: "text", Ordinal: 1, Parts: []model.Part{{Kind: "text", Text: "question " + c}}, ArtifactID: "art-" + c, Locator: "l1", Raw: []byte("{}")},
			{ID: c + "/2", ConversationID: c, ExternalID: "x2", ParentID: c + "/1", Role: "assistant", Kind: "text", Ordinal: 2, Parts: []model.Part{{Kind: "text", Text: "answer " + c}}, ArtifactID: "art-" + c, Locator: "l2", Raw: []byte("{}")},
		}
		conv := model.Conversation{ID: c, SpaceID: "sp", Provider: "chatgpt", Origin: "o", ExternalID: "e" + c, Title: c, ActiveLeafEventID: c + "/2"}
		if _, err := s.CommitBatch(ctx, owner, run, "sp", app.Batch{Conversations: []model.Conversation{conv}, Events: evs}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishImport(ctx, owner, run, "sp", "completed", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, "snapshot.db")
	if err := os.WriteFile(path, b, 0400); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return path, hex.EncodeToString(h[:])
}

func TestSourceProjectionCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	snap, sum := cliSnapshot(t, dir)
	man := filepath.Join(dir, "split-manifest.json")
	os.WriteFile(man, []byte(`{"families":[{"split":"dev","conversation_ids":["c1","c2"]},{"split":"cal","conversation_ids":["c3"]}]}`), 0600)
	runSrc := func(args ...string) ([]byte, error) {
		var out, errb bytes.Buffer
		err := run(context.Background(), args, &out, &errb)
		if errb.Len() != 0 && !strings.Contains(strings.Join(args, " "), "--progress") {
			t.Logf("stderr: %s", errb.String())
		}
		return out.Bytes(), err
	}
	scopeDir := filepath.Join(dir, "scopes")
	out, err := runSrc("source", "scope", "--split-manifest", man, "--out-dir", scopeDir, "--splits", "dev,cal", "--expect", "dev=2,cal=1")
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Status string
		Splits []struct {
			Split string
			Count int
			Sha   string `json:"scope_sha256"`
		}
	}
	if err := json.Unmarshal(out, &rep); err != nil || rep.Status != "ok" || len(rep.Splits) != 2 {
		t.Fatalf("scope output %s: %v", out, err)
	}
	if bytes.Contains(out, []byte(`"c1"`)) {
		t.Fatal("scope output prints an ID")
	}
	store := filepath.Join(dir, "dev-store")
	mf := filepath.Join(dir, "dev.manifest.json")
	out, err = runSrc("source", "project", "--snapshot", snap, "--expect-snapshot-sha", sum, "--scope-file", filepath.Join(scopeDir, "dev.ids"),
		"--split", "dev", "--time-zone", "Europe/Moscow", "--out", store, "--manifest-out", mf)
	if err != nil {
		t.Fatal(err)
	}
	disk, _ := os.ReadFile(mf)
	if !bytes.Equal(out, disk) || !bytes.Contains(out, []byte(`"schema":"g3-projection-manifest/1"`)) || bytes.Contains(out, []byte("question")) {
		t.Fatalf("stdout %s vs file %s", out, disk)
	}
	out, err = runSrc("source", "project", "verify", "--store", store, "--manifest", mf, "--snapshot", snap, "--expect-snapshot-sha", sum, "--scope-file", filepath.Join(scopeDir, "dev.ids"))
	if err != nil || !bytes.Contains(out, []byte(`"status":"ok"`)) {
		t.Fatalf("verify %s %v", out, err)
	}
	// refusal: coded, no conversation or ID content in the message, nothing created.
	bad := filepath.Join(dir, "bad.ids")
	os.WriteFile(bad, []byte("c1\nsecret-id-xyz\n"), 0600)
	out2 := filepath.Join(dir, "refused")
	out, err = runSrc("source", "project", "--snapshot", snap, "--expect-snapshot-sha", sum, "--scope-file", bad, "--split", "dev", "--time-zone", "Europe/Moscow", "--out", out2)
	if err == nil || !strings.Contains(err.Error(), "scope_unknown_id") || strings.Contains(err.Error(), "secret-id-xyz") || len(out) != 0 {
		t.Fatalf("refusal %v / %q", err, out)
	}
	if _, e := os.Stat(out2); !os.IsNotExist(e) {
		t.Fatal("refusal created --out")
	}
	// an existing --out is refused.
	_, err = runSrc("source", "project", "--snapshot", snap, "--expect-snapshot-sha", sum, "--scope-file", filepath.Join(scopeDir, "dev.ids"), "--split", "dev", "--time-zone", "Europe/Moscow", "--out", store)
	if err == nil || !strings.Contains(err.Error(), "out_exists") {
		t.Fatalf("existing out: %v", err)
	}
	// disjointness violation is refused by the generator.
	os.WriteFile(man, []byte(`{"families":[{"split":"dev","conversation_ids":["c1"]},{"split":"cal","conversation_ids":["c1"]}]}`), 0600)
	_, err = runSrc("source", "scope", "--split-manifest", man, "--out-dir", filepath.Join(dir, "scopes2"), "--splits", "dev,cal")
	if err == nil || !strings.Contains(err.Error(), "scope_overlap") {
		t.Fatalf("overlap: %v", err)
	}
}

func TestSourceProjectionCLIFlagValidation(t *testing.T) {
	dir := t.TempDir()
	cases := [][]string{
		{"source", "project"},
		{"source", "project", "--snapshot", "x"},
		{"source", "project", "--snapshot", "x", "--expect-snapshot-sha", "y", "--scope-file", "z", "--split", "dev", "--time-zone", "UTC", "--out", filepath.Join(dir, "o"), "--bogus"},
		{"source", "project", "verify"},
		{"source", "project", "verify", "--store", "x"},
		{"source", "scope"},
		{"source", "scope", "--split-manifest", "x"},
		{"source", "scope", "--split-manifest", "x", "--out-dir", filepath.Join(dir, "o"), "--expect", "dev"},
		{"source", "nope"},
		{"source", "project", "extra"},
	}
	for _, args := range cases {
		var out, errb bytes.Buffer
		if err := run(context.Background(), args, &out, &errb); err == nil || out.Len() != 0 {
			t.Fatalf("%v: err=%v out=%q", args, err, out.String())
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("invalid invocations created files: %v", ents)
	}
}

func TestSourceHelpPathsAreSideEffectFree(t *testing.T) {
	for _, path := range [][]string{{}, {"project"}, {"project", "verify"}, {"scope"}} {
		for _, h := range []string{"--help", "-h"} {
			var out, errb bytes.Buffer
			args := append(append([]string{"source"}, path...), h)
			if err := run(context.Background(), args, &out, &errb); err != nil || out.Len() == 0 || errb.Len() != 0 {
				t.Fatalf("%v: err=%v out=%d stderr=%q", args, err, out.Len(), errb.String())
			}
		}
	}
}
