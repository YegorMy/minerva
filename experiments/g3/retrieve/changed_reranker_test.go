package retrieve_test

import (
	"context"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
	"os"
	"path/filepath"
	"testing"
)

type changedProfile struct{ rerank.Reranker }

func (r changedProfile) Profile() model.RerankerProfile {
	p := r.Reranker.Profile()
	p.ModelRevision = "sol-alternate"
	p.ID = model.RerankerProfileID(p)
	return p
}
func TestRetrieveChangedReranker(t *testing.T) {
	c := newCell(t, rawKey, "", 0, false)
	c.svc.Close()
	c.b.Rerank = changedProfile{c.b.Rerank}
	c.b.Reranker = store.ProfilePin{ID: c.b.Rerank.Profile().ID, SettingsSHA: ident.HashBytes([]byte("new-reranker-config"))}
	c.b.Search = retrieve.DefaultH1().SearchProfile(c.b.Embedder.Profile().ID, c.b.Rerank.Profile().ID)
	svc, err := store.Open(context.Background(), c.b)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	got, err := retrieve.Retrieve(context.Background(), svc, retrieve.DefaultH1(), c.b, c.id, c.key, qZimorodok)
	if err == nil {
		t.Fatalf("old frozen store accepted new reranker; returned %d source items", len(got.Raw))
	}
}

func TestSaveRejectsSymlinkParent(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "private")); err != nil {
		t.Fatal(err)
	}
	pc, err := retrieve.Pack(retrieve.DefaultH1(), retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, "synthetic-private-payload")}})
	if err != nil {
		t.Fatal(err)
	}
	err = retrieve.SaveRecord(root, pc, retrieve.RetrievalRecord{TaskID: "raw/q001", Question: "q001"})
	if err == nil {
		t.Error("SaveRecord followed private symlink outside run root")
	}
	if _, e := os.Stat(filepath.Join(outside, "retrieval", "raw--q001", "payload.jsonl")); e == nil {
		t.Error("payload was written outside run root")
	}
}

func TestRecordTaskPathInjective(t *testing.T) {
	root := t.TempDir()
	pc, err := retrieve.Pack(retrieve.DefaultH1(), retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, "synthetic")}})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{"raw/q001", "raw--q001"} {
		if err := retrieve.SaveRecord(root, pc, retrieve.RetrievalRecord{TaskID: task, Question: "q001"}); err != nil {
			t.Fatalf("distinct admitted task IDs collide at %q: %v", task, err)
		}
	}
}
