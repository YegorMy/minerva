package minerva_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/source"
)

var owner = model.Auth{Principal: "test-owner", Owner: true, Writable: true}

func open(t *testing.T, root string) *minerva.Service {
	t.Helper()
	s, err := minerva.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func transcript(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func message(id, parent, role, text string) string {
	m := map[string]any{"type": role, "uuid": id, "parentUuid": parent, "sessionId": "session-1", "timestamp": "2026-10-14T12:00:00Z", "message": map[string]any{"role": role, "content": text}}
	b, _ := json.Marshal(m)
	return string(b)
}

func importFile(t *testing.T, s *minerva.Service, space, path string) model.ImportReceipt {
	t.Helper()
	r, err := s.ImportPath(context.Background(), owner, "claude", "test-laptop", space, path)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "completed" {
		t.Fatalf("receipt: %+v", r)
	}
	return r
}

func search(t *testing.T, s *minerva.Service, space, text string) model.SearchPage {
	t.Helper()
	p, err := s.SearchSources(context.Background(), owner, model.SearchQuery{SpaceID: space, Text: text, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExactEvidenceReimportRevisionAndRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := open(t, root)
	line := " { \"type\":\"user\", \"uuid\":\"u1\", \"sessionId\":\"session-1\", \"message\":{\"role\":\"user\",\"content\":\"Go remains the choice. Привет, память!\"} } "
	p := transcript(t, line, message("a1", "u1", "assistant", "Rust was only a proposal."))
	r := importFile(t, s, "personal", p)
	if r.Created != 2 {
		t.Fatalf("created=%d", r.Created)
	}
	r = importFile(t, s, "personal", p)
	if r.Created != 0 || r.Unchanged != 2 || r.Revised != 0 {
		t.Fatalf("reimport: %+v", r)
	}
	page := search(t, s, "personal", "память")
	if len(page.Results) != 1 {
		t.Fatalf("matches: %+v", page)
	}
	ref := page.Results[0].Ref
	e, err := s.OpenSource(ctx, owner, ref)
	if err != nil {
		t.Fatal(err)
	}
	if string(e.Raw) != line || e.Role != "user" || e.OccurredAt != nil {
		t.Fatalf("fidelity: %+v raw=%q", e, e.Raw)
	}
	if e.RecordedAt.IsZero() {
		t.Fatal("missing recording time")
	}
	if err := os.WriteFile(p, []byte(message("u1", "", "user", "Go remains the revised choice.")+"\n"+message("a1", "u1", "assistant", "Rust was only a proposal.")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r = importFile(t, s, "personal", p)
	if r.Revised != 1 || r.Unchanged != 1 {
		t.Fatalf("revision import: %+v", r)
	}
	e, err = s.OpenSource(ctx, owner, ref)
	if err != nil || string(e.Raw) != line {
		t.Fatalf("old revision lost: %v", err)
	}
	current, err := s.OpenSource(ctx, owner, model.SourceRef{EventID: ref.EventID})
	if err != nil || current.Revision != 2 {
		t.Fatalf("current: %+v %v", current, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, root)
	if len(search(t, s, "personal", "revised").Results) != 1 {
		t.Fatal("restart lost index")
	}
	if err := s.RebuildIndex(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if len(search(t, s, "personal", "revised").Results) != 1 {
		t.Fatal("rebuild lost evidence")
	}
}

func TestScopesKnowledgeConflictAndIdempotency(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	p := transcript(t, message("u1", "", "user", "A private architecture decision."))
	importFile(t, s, "private", p)
	importFile(t, s, "public", p)
	hit := search(t, s, "private", "decision").Results[0]
	reader := model.Auth{Principal: "specialist", Spaces: []string{"public"}}
	if _, err := s.OpenSource(ctx, reader, hit.Ref); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("leaked open: %v", err)
	}
	if _, err := s.SearchSources(ctx, reader, model.SearchQuery{SpaceID: "private", Text: "decision"}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("leaked search: %v", err)
	}
	page, err := s.SearchSources(ctx, reader, model.SearchQuery{SpaceID: "public", Text: "decision", Limit: 1})
	if err != nil || len(page.Results) != 1 {
		t.Fatalf("allowed retrieval: %+v %v", page, err)
	}
	w := model.BeliefWrite{SpaceID: "private", RecordKind: model.RecordDecision, Basis: model.BasisReported, Status: "active", Statement: "Keep Go", Evidence: []model.EvidenceRef{{Event: &hit.Ref}}, RequestID: "create-1"}
	m, err := s.Remember(ctx, owner, w)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.Remember(ctx, owner, w)
	if err != nil || retry.Ref.ID != m.Ref.ID || retry.Ref.Revision != 1 {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	w.Statement = "changed payload"
	if _, err := s.Remember(ctx, owner, w); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("idempotency mismatch: %v", err)
	}
	if _, err := s.BeliefHistory(ctx, reader, m.Ref.ID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("history leaked: %v", err)
	}
	w.ID = m.Ref.ID
	w.ExpectedRevision = 1
	var wg sync.WaitGroup
	outcomes := make(chan error, 2)
	for i := range 2 {
		wg.Go(func() {
			update := w
			update.RequestID = fmt.Sprintf("revise-%d", i)
			_, err := s.Remember(ctx, owner, update)
			outcomes <- err
		})
	}
	wg.Wait()
	close(outcomes)
	ok, conflict := 0, 0
	for err := range outcomes {
		if err == nil {
			ok++
		} else if errors.Is(err, model.ErrConflict) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("outcomes success=%d conflict=%d", ok, conflict)
	}
	history, err := s.BeliefHistory(ctx, owner, m.Ref.ID)
	if err != nil || len(history) != 2 {
		t.Fatalf("history: %+v %v", history, err)
	}
	if history[0].Author != owner.Principal {
		t.Fatal("forged authorship")
	}
	w.ID = ""
	w.ExpectedRevision = 0
	w.SpaceID = "public"
	w.RequestID = "cross-space"
	if _, err := s.Remember(ctx, owner, w); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("declassified protected evidence: %v", err)
	}
}

func TestDeleteRebuildRestartAndReimport(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := open(t, root)
	p := transcript(t, message("sensitive", "", "user", "Sensitive credential pineapple."))
	importFile(t, s, "private", p)
	hit := search(t, s, "private", "pineapple").Results[0]
	e, err := s.OpenSource(ctx, owner, hit.Ref)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.Remember(ctx, owner, model.BeliefWrite{SpaceID: "private", RecordKind: model.RecordNote, Basis: model.BasisReported, Status: "active", Statement: "Derived pineapple credential", Evidence: []model.EvidenceRef{{Event: &hit.Ref}}, RequestID: "derived"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.DeleteArtifact(ctx, owner, e.ArtifactID)
	if err != nil || !r.ServingDenied || r.Memories != 1 {
		t.Fatalf("delete: %+v %v", r, err)
	}
	if _, err := s.OpenSource(ctx, owner, hit.Ref); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("deleted source: %v", err)
	}
	if _, err := s.BeliefHistory(ctx, owner, m.Ref.ID); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("derived leak: %v", err)
	}
	if err := s.RebuildIndex(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if len(search(t, s, "private", "pineapple").Results) != 0 {
		t.Fatal("index resurrection")
	}
	if _, err := s.ImportPath(ctx, owner, "claude", "test-laptop", "private", p); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("reimport resurrected: %v", err)
	}
	files := 0
	if err := filepath.WalkDir(filepath.Join(root, "blobs"), func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			files++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if files != 0 {
		t.Fatal("blocked reimport recreated managed blob")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, root)
	if len(search(t, s, "private", "pineapple").Results) != 0 {
		t.Fatal("restart resurrection")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "deletions.jsonl"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if leaked, err := minerva.Open(ctx, root); err == nil {
		leaked.Close()
		t.Fatal("served with rolled-back deletion journal")
	}
}

func TestFailedBatchReplay(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(ctx, root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	a := &faultAdapter{fail: true}
	s, err := minerva.New(repo, repo, blobs, a)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	lines := make([]string, 140)
	for i := range lines {
		lines[i] = message(fmt.Sprintf("m-%d", i), "", "user", fmt.Sprintf("checkpoint event number %d", i))
	}
	p := transcript(t, lines...)
	snapshot, cleanup, err := source.Capture(ctx, p, "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	r, err := s.ImportSnapshot(ctx, owner, "fault", "test-laptop", "private", snapshot)
	if err == nil || r.Status != "failed" || r.Created == 0 {
		t.Fatalf("failure receipt: %+v %v", r, err)
	}
	committed := r.Created
	a.fail = false
	r, err = s.ImportSnapshot(ctx, owner, "fault", "test-laptop", "private", snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if r.Created+committed != 140 || r.Unchanged != committed {
		t.Fatalf("replay duplicated/lost evidence: %+v previously=%d", r, committed)
	}
}

type faultAdapter struct{ fail bool }

func (*faultAdapter) ID() string { return "fault" }
func (*faultAdapter) Inspect(context.Context, source.Snapshot) (source.Manifest, error) {
	return source.Manifest{Adapter: "fault", Version: "1", Files: 1}, nil
}
func (a *faultAdapter) Open(_ context.Context, s source.Snapshot, _ source.Checkpoint) (source.Stream, error) {
	records := []source.Record{{Conversation: &source.Conversation{Key: "fixture", Title: "recovery"}}}
	for i := range 140 {
		records = append(records, source.Record{File: s.Files[0].Path, Locator: fmt.Sprintf("line:%d", i+1), Event: &source.Event{Key: fmt.Sprintf("m-%d", i), ConversationKey: "fixture", Ordinal: int64(i), Role: "user", Kind: "message", Parts: []model.Part{{Kind: "text", Text: fmt.Sprintf("checkpoint event number %d", i)}}, Raw: json.RawMessage(message(fmt.Sprintf("m-%d", i), "", "user", fmt.Sprintf("checkpoint event number %d", i)))}})
	}
	return &faultStream{SliceStream: source.SliceStream{Records: records, Fingerprint: s.Fingerprint}, fail: a.fail}, nil
}

type faultStream struct {
	source.SliceStream
	fail bool
}

func (s *faultStream) Next(ctx context.Context) (source.Record, error) {
	if s.fail && s.Position == 125 {
		return source.Record{}, fmt.Errorf("injected importer termination")
	}
	return s.SliceStream.Next(ctx)
}

func TestMalformedSourceRejectedBeforeCommit(t *testing.T) {
	s := open(t, t.TempDir())
	p := transcript(t, message("u", "", "user", "valid content"), "{ malformed-secret-content")
	r, err := s.ImportPath(context.Background(), owner, "claude", "test-laptop", "private", p)
	if err == nil || r.Created != 0 || strings.Contains(err.Error(), "malformed-secret-content") {
		t.Fatalf("invalid source accepted: %+v %v", r, err)
	}
	if len(search(t, s, "private", "content").Results) != 0 {
		t.Fatal("inspection failure committed evidence")
	}
}

func TestOverlappingExportsDoNotCreateRevisionsFromOrder(t *testing.T) {
	s := open(t, t.TempDir())
	dir := t.TempDir()
	body := []byte(message("same-id", "", "user", "overlapping native evidence") + "\n")
	for _, name := range []string{"a.jsonl", "b.jsonl"} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := importFile(t, s, "private", dir)
	if r.Created != 1 || r.Revised != 0 || r.Unchanged != 1 {
		t.Fatalf("overlap duplicated: %+v", r)
	}
	r = importFile(t, s, "private", dir)
	if r.Created != 0 || r.Revised != 0 || r.Unchanged != 2 {
		t.Fatalf("replay revised identical evidence: %+v", r)
	}
}

func TestHostGateFailsClosedAndFiltersBeforeResultLimit(t *testing.T) {
	ctx := context.Background()
	var revoked atomic.Bool
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if revoked.Load() && (r.Operation == policy.SourceRead || r.Operation == policy.SourceIngest || r.Operation == policy.Backup) {
			return errors.New("private gate reason must not escape")
		}
		return nil
	})
	s, err := minerva.Open(ctx, t.TempDir(), minerva.WithPolicyGate(gate))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := transcript(t, message("u", "", "user", "gate protected evidence"))
	importFile(t, s, "private", p)
	hit := search(t, s, "private", "protected").Results[0]
	revoked.Store(true)
	if _, err := s.OpenSource(ctx, owner, hit.Ref); !errors.Is(err, model.ErrDenied) || strings.Contains(err.Error(), "private gate") {
		t.Fatalf("gate bypass or disclosure: %v", err)
	}
	if page := search(t, s, "private", "protected"); len(page.Results) != 0 {
		t.Fatal("search leaked object denied by gate")
	}
	if _, err := s.ImportPath(ctx, owner, "claude", "test-laptop", "private", "/nonexistent/source"); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("read source before safety gate: %v", err)
	}
	if err := s.Backup(ctx, owner, filepath.Join(t.TempDir(), "backup")); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("backup bypassed gate: %v", err)
	}
}
