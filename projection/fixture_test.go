package projection

// Synthetic fixtures only. The snapshot is a real Minerva DB built through the public store API,
// closed and copied to a read-only file (like g3/private/snapshot/minerva.db, but fake).

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

const (
	fxSpace    = "sp"
	fxProvider = "chatgpt"
	fxOrigin   = "o1"
	blobMarker = "BLOBMARKER-must-never-be-read"
	offMarker  = "OFFPATH-MARKER-secret"
	foreignTxt = "FOREIGN-SPLIT-MARKER"
)

var fxOwner = model.Auth{Principal: "fx", Owner: true}

type fixture struct {
	dir     string
	snap    string
	snapSHA string
	dev     string // scope file: conv-A
	cal     string // scope file: conv-B
}

func sha256File(t testing.TB, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (f *fixture) out(name string) string { return filepath.Join(f.dir, name) }

func writeScope(t testing.TB, path string, ids ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(ids, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func fxEvent(conv, id, parent, role, kind string, ord int64, at *time.Time, raw string, parts ...model.Part) model.Event {
	return model.Event{ID: id, ConversationID: conv, ExternalID: "x-" + id, ParentID: parent, Role: role, Kind: kind,
		Ordinal: ord, OccurredAt: at, Raw: []byte(raw), Parts: parts, Locator: "l:" + id}
}

func tp(text string) model.Part { return model.Part{Kind: "text", Text: text} }

var (
	fxT1 = time.Date(2026, 3, 2, 10, 0, 0, 123000000, time.FixedZone("p3", 3*3600))
	fxT2 = time.Date(2026, 3, 2, 7, 1, 0, 0, time.UTC)
)

// Visible text of conv-A (split.py definition): non-blank text/audio_transcription parts of
// visible user/assistant text events on the active path, joined by LF.
var visibleA = []string{"Привет <мир> & co", "second part", "answer v2 — ünï", "last"}

func visibleBytes(parts []string) int64 {
	n := int64(0)
	for _, p := range parts {
		n += int64(len(p))
	}
	return n + int64(len(parts)-1)
}

func newFixture(t testing.TB) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{dir: t.TempDir()}
	root := filepath.Join(f.dir, "build")
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(ctx, root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	imp := func(origin string, arts []string, conv model.Conversation, evs []model.Event) {
		t.Helper()
		var as []app.Artifact
		for _, id := range arts {
			as = append(as, app.Artifact{ID: id, SpaceID: fxSpace, Digest: "dg-" + id, Size: int64(len(id)) * 11, Blob: blobMarker + "/" + id})
		}
		run, err := s.BeginImport(ctx, fxOwner, fxSpace, fxProvider, origin, "fp-"+arts[0]+conv.ID, as)
		if err != nil {
			t.Fatal(err)
		}
		conv.SpaceID, conv.Provider, conv.Origin = fxSpace, fxProvider, origin
		if conv.ExternalID == "" {
			conv.ExternalID = "ext-" + conv.ID
		}
		if _, err := s.CommitBatch(ctx, fxOwner, run, fxSpace, app.Batch{Conversations: []model.Conversation{conv}, Events: evs}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishImport(ctx, fxOwner, run, fxSpace, "completed", 0); err != nil {
			t.Fatal(err)
		}
	}
	setArt := func(evs []model.Event, art string) []model.Event {
		for i := range evs {
			if evs[i].ArtifactID == "" {
				evs[i].ArtifactID = art
			}
		}
		return evs
	}
	// conv-A: branching conversation. Path e1(system) e2(user) e4(assistant, rev 2) e5(hidden) e7(tool) e6(user).
	partRaw := model.Part{Kind: "text", Text: "second part", Raw: []byte(`{ "k" : [1, 2] }`)}
	evA := func(e4 string) []model.Event {
		e3 := fxEvent("conv-A", "A/e3", "A/e1", "user", "text", 3, &fxT1, `{}`, tp(offMarker))
		e3.ArtifactID = "art-off"
		return setArt([]model.Event{
			fxEvent("conv-A", "A/e1", "", "system", "text", 1, nil, `{}`, tp("system prompt é")),
			fxEvent("conv-A", "A/e2", "A/e1", "user", "text", 2, &fxT1, `{ "metadata" : {"x":1} }`, tp("Привет <мир> & co"), partRaw),
			e3,
			fxEvent("conv-A", "A/e4", "A/e2", "assistant", "text", 4, nil, `{}`, tp(e4)),
			fxEvent("conv-A", "A/e5", "A/e4", "assistant", "text", 5, &fxT2, `{"metadata":{"is_visually_hidden_from_conversation":true}}`, tp("hidden text")),
			fxEvent("conv-A", "A/e7", "A/e5", "tool", "text", 6, &fxT2, `{}`, tp("tool output")),
			fxEvent("conv-A", "A/e6", "A/e7", "user", "text", 7, &fxT2, `{}`, model.Part{Kind: "code", Text: "print(1)"}, tp("last"), tp(""), tp("  ")),
		}, "art-1")
	}
	imp(fxOrigin, []string{"art-1", "art-off"}, model.Conversation{ID: "conv-A", Title: "Alpha é", ActiveLeafEventID: "A/e6"}, evA("answer v1"))
	// second import: same e2 under another artifact (second occurrence), e4 revised to revision 2.
	second := evA("answer v2 — ünï")
	for i := range second {
		second[i].ArtifactID = "art-2"
		second[i].Locator = "l2:" + second[i].ID
	}
	imp(fxOrigin, []string{"art-2", "art-off"}, model.Conversation{ID: "conv-A", Title: "Alpha é", ActiveLeafEventID: "A/e6"}, second[1:2:2])
	imp(fxOrigin, []string{"art-2"}, model.Conversation{ID: "conv-A", Title: "Alpha é", ActiveLeafEventID: "A/e6"}, second[3:4:4])
	// conv-B (cal) and conv-C (foreign split).
	imp(fxOrigin, []string{"art-3"}, model.Conversation{ID: "conv-B", Title: "Beta", ActiveLeafEventID: "B/b2"}, setArt([]model.Event{
		fxEvent("conv-B", "B/b1", "", "user", "text", 1, &fxT1, `{}`, tp("beta question")),
		fxEvent("conv-B", "B/b2", "B/b1", "assistant", "text", 2, &fxT2, `{}`, tp("beta answer")),
	}, "art-3"))
	imp(fxOrigin, []string{"art-4"}, model.Conversation{ID: "conv-C", Title: "Gamma", ActiveLeafEventID: "C/c1"}, setArt([]model.Event{
		fxEvent("conv-C", "C/c1", "", "user", "text", 1, &fxT1, `{}`, tp(foreignTxt)),
	}, "art-4"))
	// broken or unsupported conversations (each only used by refusal tests).
	imp("o2", []string{"art-5"}, model.Conversation{ID: "conv-D", Title: "other origin", ActiveLeafEventID: "D/d1"}, setArt([]model.Event{
		fxEvent("conv-D", "D/d1", "", "user", "text", 1, &fxT1, `{}`, tp("other origin")),
	}, "art-5"))
	imp(fxOrigin, []string{"art-6"}, model.Conversation{ID: "conv-E", Title: "dangling", ActiveLeafEventID: "E/x1"}, setArt([]model.Event{
		fxEvent("conv-E", "E/x1", "E/ghost", "user", "text", 1, &fxT1, `{}`, tp("dangling parent")),
	}, "art-6"))
	imp(fxOrigin, []string{"art-7"}, model.Conversation{ID: "conv-F", Title: "no leaf", ActiveLeafEventID: ""}, setArt([]model.Event{
		fxEvent("conv-F", "F/f1", "", "user", "text", 1, &fxT1, `{}`, tp("no leaf")),
	}, "art-7"))
	imp(fxOrigin, []string{"art-8"}, model.Conversation{ID: "conv-G", Title: "cycle", ActiveLeafEventID: "G/g1"}, setArt([]model.Event{
		fxEvent("conv-G", "G/g1", "G/g2", "user", "text", 1, &fxT1, `{}`, tp("cycle one")),
		fxEvent("conv-G", "G/g2", "G/g1", "user", "text", 2, &fxT1, `{}`, tp("cycle two")),
	}, "art-8"))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(root, "minerva.db"+suffix)); err == nil {
			t.Fatalf("fixture store left %s behind", suffix)
		}
	}
	snapDir := filepath.Join(f.dir, "snapshot")
	if err := os.MkdirAll(snapDir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	f.snap = filepath.Join(snapDir, "minerva.db")
	if err := os.WriteFile(f.snap, b, 0400); err != nil {
		t.Fatal(err)
	}
	f.snapSHA = sha256File(t, f.snap)
	f.dev = f.out("dev.ids")
	f.cal = f.out("cal.ids")
	writeScope(t, f.dev, "conv-A")
	writeScope(t, f.cal, "conv-B")
	return f
}

func (f *fixture) request(split, scope, out string) Request {
	return Request{SnapshotPath: f.snap, ExpectSnapshotSHA: f.snapSHA, ScopeFile: scope, OutDir: out,
		ManifestOut: out + ".manifest.json", Split: split, Zone: "Europe/Moscow"}
}

func (f *fixture) projectDev(t testing.TB, name string) (Manifest, string) {
	t.Helper()
	out := f.out(name)
	m, err := Project(context.Background(), f.request("dev", f.dev, out))
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	return m, out
}

// rawDB opens a SQLite file for the TEST's own independent reads, read-only and immutable.
func rawDB(t testing.TB, path string) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// rows returns every row of query as one string per row, columns joined by "|", sorted.
func rows(t testing.TB, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	r, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer r.Close()
	cols, _ := r.Columns()
	var out []string
	for r.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := r.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		var parts []string
		for _, v := range vals {
			switch x := v.(type) {
			case []byte:
				parts = append(parts, "b:"+string(x))
			default:
				parts = append(parts, fmt.Sprint(x))
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	sort.Strings(out)
	return out
}

func storeDB(t testing.TB, dir string) *sql.DB { return rawDB(t, filepath.Join(dir, "minerva.db")) }

func copyDir(t testing.TB, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0700); err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.IsDir() {
			copyDir(t, filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()))
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func listDir(t testing.TB, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		info, _ := e.Info()
		out = append(out, fmt.Sprintf("%s:%d:%d:%o", e.Name(), info.Size(), info.ModTime().UnixNano(), info.Mode()))
	}
	return out
}

func mustCode(t testing.TB, err error, want string) {
	t.Helper()
	if Code(err) != want {
		t.Fatalf("got error %v (code %q), want code %q", err, Code(err), want)
	}
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }
