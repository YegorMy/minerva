package minerva_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

// spanAdapter turns a JSON control file into one conversation with events whose
// parts are exactly the (JSON-decoded) strings of the file.
type spanAdapter struct{}

type spanFile struct {
	Conv   string `json:"conv"`
	Title  string `json:"title"`
	Leaf   string `json:"leaf"`
	Events []struct {
		Key   string   `json:"key"`
		Parts []string `json:"parts"`
	} `json:"events"`
}

func (spanAdapter) ID() string { return "spanfix" }
func (spanAdapter) Inspect(context.Context, source.Snapshot) (source.Manifest, error) {
	return source.Manifest{Adapter: "spanfix", Version: "1", Files: 1}, nil
}
func (spanAdapter) Open(_ context.Context, s source.Snapshot, _ source.Checkpoint) (source.Stream, error) {
	p, err := s.Path(s.Files[0])
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var f spanFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	recs := []source.Record{{Conversation: &source.Conversation{Key: f.Conv, Title: f.Title, ActiveLeafKey: f.Leaf}}}
	for i, e := range f.Events {
		var parts []model.Part
		for _, t := range e.Parts {
			parts = append(parts, model.Part{Kind: "text", Text: t})
		}
		recs = append(recs, source.Record{File: s.Files[0].Path, Locator: fmt.Sprintf("event:%d", i), Event: &source.Event{Key: e.Key, ConversationKey: f.Conv, Ordinal: int64(i), Role: "user", Kind: "message", Parts: parts, Raw: json.RawMessage(`{}`)}})
	}
	return &source.SliceStream{Records: recs, Fingerprint: s.Fingerprint}, nil
}

type spanEvent struct {
	Key   string   `json:"key"`
	Parts []string `json:"parts"`
}

type spanEnv struct {
	t    *testing.T
	s    *minerva.Service
	root string
}

func newSpanEnv(t *testing.T) *spanEnv {
	t.Helper()
	root := t.TempDir()
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.Open(context.Background(), root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	s, err := minerva.New(repo, repo, blobs, spanAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &spanEnv{t: t, s: s, root: root}
}

// importSpans imports a control file and returns its artifact digest and file path.
func (e *spanEnv) importSpans(leaf string, events ...spanEvent) (digest, file string, r model.ImportReceipt) {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"conv": "c1", "title": "Spans", "leaf": leaf, "events": events})
	dir := e.t.TempDir()
	p := filepath.Join(dir, "span.jsonl")
	if err := os.WriteFile(p, b, 0600); err != nil {
		e.t.Fatal(err)
	}
	snap, cleanup, err := source.Capture(context.Background(), p, "claude")
	if err != nil {
		e.t.Fatal(err)
	}
	defer cleanup()
	r, err = e.s.ImportSnapshot(context.Background(), owner, "spanfix", "origin", "personal", snap)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap.Files[0].SHA256, snap.Files[0].Path, r
}

func lookupKey(event string) model.LookupKey {
	return model.LookupKey{Provider: "spanfix", Origin: "origin", Space: "personal", ConversationExternalID: "c1", EventExternalID: event}
}

func TestSpanExactBytes(t *testing.T) {
	ctx := context.Background()
	e := newSpanEnv(t)
	cyr := "Привет, память!"
	emoji := "ok 😀 done"
	comb := "éx" // e + combining acute, then x
	crlf := "one\r\ntwo"
	esc := "tab\there \"quoted\" é \\ end"
	e.importSpans("", spanEvent{"a", []string{cyr, emoji}}, spanEvent{"b", []string{comb, crlf, esc}})
	a, err := e.s.LookupCurrent(ctx, owner, lookupKey("a"))
	if err != nil || a.Revision != 1 || a.Parts != 2 {
		t.Fatalf("lookup a: %+v %v", a, err)
	}
	b, err := e.s.LookupCurrent(ctx, owner, lookupKey("b"))
	if err != nil || b.Parts != 3 {
		t.Fatalf("lookup b: %+v %v", b, err)
	}
	cases := []struct {
		name      string
		ev        model.EventRef
		part      int
		text      string
		sub       string
		wantStart int
	}{
		{"cyrillic", a, 0, cyr, "память", len("Привет, ")},
		{"emoji", a, 1, emoji, "😀", len("ok ")},
		{"emoji part1 whole", a, 1, emoji, emoji, 0},
		{"combining", b, 0, comb, "́x", len("e")},
		{"crlf", b, 1, crlf, "\r\ntwo", len("one")},
		{"json escapes", b, 2, esc, "\"quoted\" é", len("tab\there ")},
	}
	for _, c := range cases {
		ref := model.SpanRef{EventID: c.ev.EventID, Revision: c.ev.Revision, PartIndex: c.part, Start: c.wantStart, End: c.wantStart + len(c.sub)}
		q, err := e.s.OpenSpan(ctx, owner, ref)
		if err != nil || q.Text != c.sub {
			t.Fatalf("%s: %q %v", c.name, q.Text, err)
		}
		if q.Role != "user" || q.ConversationID == "" || q.ContextID == "" {
			t.Fatalf("%s: quote metadata %+v", c.name, q)
		}
		sum := sha256.Sum256([]byte(c.text))
		ref.PartSHA256 = hex.EncodeToString(sum[:])
		if q, err := e.s.OpenSpan(ctx, owner, ref); err != nil || q.Text != c.sub {
			t.Fatalf("%s with digest: %q %v", c.name, q.Text, err)
		}
	}
}

func TestSpanRejections(t *testing.T) {
	ctx := context.Background()
	e := newSpanEnv(t)
	e.importSpans("", spanEvent{"a", []string{"Привет 😀", "second"}})
	a, _ := e.s.LookupCurrent(ctx, owner, lookupKey("a"))
	text := "Привет 😀"
	base := model.SpanRef{EventID: a.EventID, Revision: 1}
	bad := map[string]model.SpanRef{
		"empty":          {EventID: a.EventID, Revision: 1, Start: 2, End: 2},
		"inverted":       {EventID: a.EventID, Revision: 1, Start: 4, End: 2},
		"negative":       {EventID: a.EventID, Revision: 1, Start: -1, End: 2},
		"end past text":  {EventID: a.EventID, Revision: 1, Start: 0, End: len(text) + 1},
		"mid-rune start": {EventID: a.EventID, Revision: 1, Start: 1, End: 4},
		"mid-rune end":   {EventID: a.EventID, Revision: 1, Start: 0, End: 3},
		"mid-emoji":      {EventID: a.EventID, Revision: 1, Start: len("Привет "), End: len("Привет ") + 2},
		"wrong part":     {EventID: a.EventID, Revision: 1, PartIndex: 2, Start: 0, End: 1},
		"negative part":  {EventID: a.EventID, Revision: 1, PartIndex: -1, Start: 0, End: 1},
		"revision zero":  {EventID: a.EventID, Revision: 0, Start: 0, End: 1},
		"no revision":    {EventID: a.EventID, Revision: 9, Start: 0, End: 1},
		"sha mismatch":   {EventID: a.EventID, Revision: 1, Start: 0, End: 2, PartSHA256: "00"},
	}
	for name, ref := range bad {
		if _, err := e.s.OpenSpan(ctx, owner, ref); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	base.Start, base.End = 0, len(text)
	if q, err := e.s.OpenSpan(ctx, owner, base); err != nil || q.Text != text {
		t.Fatalf("whole part: %q %v", q.Text, err)
	}
	if _, err := e.s.OpenSpan(ctx, owner, model.SpanRef{EventID: "evt_missing", Revision: 1, Start: 0, End: 1}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing event: %v", err)
	}
	if _, err := e.s.OpenSpan(ctx, model.Auth{Principal: "scoped", Spaces: []string{"other"}}, base); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("scope: %v", err)
	}
}

func TestEvidenceRefExactlyOne(t *testing.T) {
	sp := &model.SpanRef{EventID: "e", Revision: 1, Start: 0, End: 1}
	ev := &model.SourceRef{EventID: "e", Revision: 1}
	for name, c := range map[string]struct {
		r  model.EvidenceRef
		ok bool
	}{
		"none": {model.EvidenceRef{}, false}, "both": {model.EvidenceRef{Event: ev, Span: sp}, false},
		"event": {model.EvidenceRef{Event: ev}, true}, "span": {model.EvidenceRef{Span: sp}, true},
		"empty span": {model.EvidenceRef{Span: &model.SpanRef{EventID: "e", Revision: 1}}, false},
	} {
		if err := c.r.Validate(); (err == nil) != c.ok || (err != nil && !errors.Is(err, model.ErrInvalid)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRevisionsOccurrencesAndDeletion(t *testing.T) {
	ctx := context.Background()
	e := newSpanEnv(t)
	d1, f1, r1 := e.importSpans("", spanEvent{"a", []string{"old text here"}})
	if r1.Created != 1 {
		t.Fatalf("%+v", r1)
	}
	a1, _ := e.s.LookupCurrent(ctx, owner, lookupKey("a"))
	old := model.SpanRef{EventID: a1.EventID, Revision: 1, Start: 0, End: 3}
	d2, f2, r2 := e.importSpans("", spanEvent{"a", []string{"new text, changed"}})
	if r2.Revised != 1 {
		t.Fatalf("%+v", r2)
	}
	a2, err := e.s.LookupCurrent(ctx, owner, lookupKey("a"))
	if err != nil || a2.Revision != 2 || a2.EventID != a1.EventID {
		t.Fatalf("current: %+v %v", a2, err)
	}
	if q, err := e.s.OpenSpan(ctx, owner, old); err != nil || q.Text != "old" {
		t.Fatalf("old span: %q %v", q.Text, err)
	}
	if q, err := e.s.OpenSpan(ctx, owner, model.SpanRef{EventID: a2.EventID, Revision: 2, Start: 0, End: 3}); err != nil || q.Text != "new" {
		t.Fatalf("new span: %q %v", q.Text, err)
	}
	// Occurrence of the first artifact is revision 1, not the current revision.
	ref, err := e.s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: d1, Locator: f1 + "#event:0"})
	if err != nil || ref.Revision != 1 || ref.EventID != a1.EventID {
		t.Fatalf("occurrence 1: %+v %v", ref, err)
	}
	ref, err = e.s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: d2, Locator: f2 + "#event:0"})
	if err != nil || ref.Revision != 2 {
		t.Fatalf("occurrence 2: %+v %v", ref, err)
	}
	if _, err := e.s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: d1, Locator: f1 + "#event:7"}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown locator: %v", err)
	}
	if _, err := e.s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: d1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("empty selector: %v", err)
	}
	if _, err := e.s.LookupOccurrence(ctx, model.Auth{Principal: "scoped", Spaces: []string{"other"}}, model.OccurrenceSelector{ArtifactSHA256: d1, Locator: f1 + "#event:0"}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("scoped lookup: %v", err)
	}
	// Deleting one artifact denies the whole event history.
	ev, err := e.s.OpenSource(ctx, owner, model.SourceRef{EventID: a1.EventID, Revision: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteArtifact(ctx, owner, ev.ArtifactID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.OpenSpan(ctx, owner, old); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("old after delete: %v", err)
	}
	if _, err := e.s.OpenSpan(ctx, owner, model.SpanRef{EventID: a2.EventID, Revision: 2, Start: 0, End: 3}); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("new after delete: %v", err)
	}
	if _, err := e.s.LookupCurrent(ctx, owner, lookupKey("a")); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("lookup after delete: %v", err)
	}
	if _, err := e.s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: d1, Locator: f1 + "#event:0"}); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("occurrence after delete: %v", err)
	}
}

func TestLookupCurrentErrorsAndAmbiguity(t *testing.T) {
	ctx := context.Background()
	e := newSpanEnv(t)
	d, f, _ := e.importSpans("", spanEvent{"a", []string{"x"}})
	if _, err := e.s.LookupCurrent(ctx, owner, lookupKey("zzz")); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := e.s.LookupCurrent(ctx, owner, model.LookupKey{Provider: "spanfix"}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("incomplete key: %v", err)
	}
	// Force two distinct events behind one (digest, locator): unreachable through
	// the importer, so inject a second occurrence row directly.
	ref, err := e.s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: d, Locator: f + "#event:0"})
	if err != nil {
		t.Fatal(err)
	}
	db := openRaw(t, e)
	for _, q := range []string{
		`INSERT INTO events(id,conversation_id,current_revision) SELECT 'evt_twin',conversation_id,1 FROM events WHERE id='` + ref.EventID + `'`,
		`INSERT INTO event_revisions SELECT 'evt_twin',1,artifact_id,digest,body,raw,part_raw FROM event_revisions WHERE event_id='` + ref.EventID + `'`,
		`INSERT INTO occurrences SELECT 'evt_twin',1,artifact_id,locator,ordinal FROM occurrences WHERE event_id='` + ref.EventID + `'`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.s.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: d, Locator: f + "#event:0"}); !errors.Is(err, model.ErrAmbiguous) {
		t.Fatalf("ambiguous: %v", err)
	}
}

func TestContextsAndActiveLeaf(t *testing.T) {
	ctx := context.Background()
	e := newSpanEnv(t)
	root, err := e.s.RootContext(ctx, owner)
	if err != nil || root.Kind != model.ContextRoot || root.ID != app.RootContextID() {
		t.Fatalf("root: %+v %v", root, err)
	}
	e.importSpans("b", spanEvent{"a", []string{"x"}}, spanEvent{"b", []string{"y"}})
	e.importSpans("b", spanEvent{"a", []string{"x"}}, spanEvent{"b", []string{"y"}}, spanEvent{"c", []string{"z"}})
	convID := app.ConversationID("personal", "spanfix", "origin", "c1")
	c, err := e.s.ContextForConversation(ctx, owner, convID)
	if err != nil || c.Kind != model.ContextConversation || c.Label != "Spans" || c.ExternalKey != convID || c.ID != app.ConversationContextID(convID) {
		t.Fatalf("conversation context: %+v %v", c, err)
	}
	if _, err := e.s.ContextForConversation(ctx, owner, "conv_missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing conversation: %v", err)
	}
	if _, err := e.s.ContextForConversation(ctx, model.Auth{Principal: "scoped", Spaces: []string{"other"}}, convID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("scoped context: %v", err)
	}
	db := openRaw(t, e)
	var roots, convs int
	var leaf string
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM contexts WHERE kind='root'),(SELECT count(*) FROM contexts WHERE kind='conversation'),(SELECT active_leaf_event_id FROM conversations WHERE id=?)`, convID).Scan(&roots, &convs, &leaf); err != nil {
		t.Fatal(err)
	}
	if roots != 1 || convs != 1 {
		t.Fatalf("roots=%d conversation contexts=%d", roots, convs)
	}
	if want := app.EventID("personal", "spanfix", "origin", "c1", "b"); leaf != want {
		t.Fatalf("active leaf %q want %q", leaf, want)
	}
	// The column mirrors the provider's current selection: an import without a
	// leaf clears it, and a later import with a leaf restores it.
	known := leaf
	e.importSpans("", spanEvent{"a", []string{"x"}}, spanEvent{"b", []string{"y"}})
	if err := db.QueryRow(`SELECT active_leaf_event_id FROM conversations WHERE id=?`, convID).Scan(&leaf); err != nil || leaf != "" {
		t.Fatalf("leaf not cleared: %q %v", leaf, err)
	}
	e.importSpans("b", spanEvent{"a", []string{"x"}}, spanEvent{"b", []string{"y"}})
	if err := db.QueryRow(`SELECT active_leaf_event_id FROM conversations WHERE id=?`, convID).Scan(&leaf); err != nil || leaf != known {
		t.Fatalf("leaf not restored: %q %v", leaf, err)
	}
	// A leaf event can be resolved through the lookup identity.
	if h, err := e.s.LookupCurrent(ctx, owner, lookupKey("b")); err != nil || h.EventID != leaf {
		t.Fatalf("leaf lookup: %+v %v", h, err)
	}
}

func TestReimportIsIdempotentForContexts(t *testing.T) {
	e := newSpanEnv(t)
	ev := []spanEvent{{"a", []string{"x"}}}
	_, _, r1 := e.importSpans("a", ev...)
	_, _, r2 := e.importSpans("a", ev...)
	if r1.Created != 1 || r2.Created != 0 || r2.Revised != 0 || r2.Unchanged != 1 {
		t.Fatalf("%+v %+v", r1, r2)
	}
}

func TestOpenConversationActiveLeaf(t *testing.T) {
	ctx := context.Background()
	e := newSpanEnv(t)
	convID := app.ConversationID("personal", "spanfix", "origin", "c1")
	if _, err := e.s.OpenConversation(ctx, owner, convID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	e.importSpans("", spanEvent{"a", []string{"x"}}, spanEvent{"b", []string{"y"}})
	c, err := e.s.OpenConversation(ctx, owner, convID)
	if err != nil || c.ActiveLeafEventID != "" || c.Title != "Spans" || c.SpaceID != "personal" || c.Provider != "spanfix" || c.Origin != "origin" || c.ExternalID != "c1" {
		t.Fatalf("unknown leaf: %+v %v", c, err)
	}
	want := app.EventID("personal", "spanfix", "origin", "c1", "b")
	for i := 0; i < 2; i++ {
		e.importSpans("b", spanEvent{"a", []string{"x"}}, spanEvent{"b", []string{"y"}})
		if c, err = e.s.OpenConversation(ctx, owner, convID); err != nil || c.ActiveLeafEventID != want {
			t.Fatalf("leaf round %d: %+v %v", i, c, err)
		}
	}
	if _, err := e.s.OpenConversation(ctx, model.Auth{Principal: "scoped", Spaces: []string{"other"}}, convID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("scope: %v", err)
	}
}

func TestContextRepairOnOpen(t *testing.T) {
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
	s, err := minerva.New(repo, repo, blobs, spanAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	e := &spanEnv{t: t, s: s, root: root}
	e.importSpans("", spanEvent{"a", []string{"x"}})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate v3 committed without the backfill.
	db := openRaw(t, e)
	if _, err := db.Exec(`DELETE FROM contexts`); err != nil {
		t.Fatal(err)
	}
	counts := func() (n int) {
		if err := db.QueryRow(`SELECT count(*) FROM contexts`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	for round := 0; round < 2; round++ {
		blobs, _ := blobfs.New(filepath.Join(root, "blobs"))
		repo, err := sqlite.Open(ctx, root, blobs)
		if err != nil {
			t.Fatal(err)
		}
		if n := counts(); n != 2 {
			t.Fatalf("round %d: contexts=%d want root+conversation", round, n)
		}
		repo.Close()
	}
}
