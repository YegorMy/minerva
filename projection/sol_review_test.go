package projection

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func solWriteManifest(t *testing.T, path string, m Manifest) {
	t.Helper()
	b, err := m.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSolProjectionVerifyBindsScopeAndDefinition(t *testing.T) {
	f := newFixture(t)
	m, out := f.projectDev(t, "baseline")
	for _, which := range []string{"scope", "definition"} {
		t.Run(which, func(t *testing.T) {
			bad := m
			if which == "scope" {
				bad.ScopeSHA256 = ScopeSHA([]string{"a-different-conversation"})
				bad.SourceNamespace = Namespace(bad.Split, bad.SnapshotSHA256, bad.ScopeSHA256, bad.TimeBindingSHA256)
			} else {
				bad.VisibleBytesDef = "unknown-definition/42"
			}
			p := f.out("bad-" + which + ".json")
			solWriteManifest(t, p, bad)
			rep, err := Verify(context.Background(), VerifyRequest{StoreDir: out, ManifestPath: p, SnapshotPath: f.snap, ExpectSnapshotSHA: f.snapSHA})
			if err == nil {
				t.Fatalf("verify accepted inconsistent %s: %+v", which, rep)
			}
		})
	}
}

func TestSolProjectionEmptyManifestMustRefuseNotPanic(t *testing.T) {
	f := newFixture(t)
	m, out := f.projectDev(t, "baseline")
	m.PerConversation = nil
	m.ScopeCount = 0
	m.Counts.Conversations = 0
	m.ScopeSHA256 = ScopeSHA(nil)
	m.SourceNamespace = Namespace(m.Split, m.SnapshotSHA256, m.ScopeSHA256, m.TimeBindingSHA256)
	p := f.out("empty.json")
	solWriteManifest(t, p, m)
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("Verify panicked on empty manifest: %v", r)
		}
	}()
	if _, err := Verify(context.Background(), VerifyRequest{StoreDir: out, ManifestPath: p}); err == nil {
		t.Fatal("empty manifest accepted")
	}
}

func TestSolProjectionSnapshotVerifyChecksVerbatimRows(t *testing.T) {
	f := newFixture(t)
	m, out := f.projectDev(t, "baseline")
	// Keep event IDs, revisions, digest strings and visible counts, but change raw attribution
	// and one occurrence. Recompute the candidate's own store hash. A snapshot cross-check
	// must still reject: the supplied, hash-pinned original snapshot has neither change.
	db := mustOpenRW(t, filepath.Join(out, "minerva.db"))
	if _, err := db.Exec(`UPDATE event_revisions SET raw=? WHERE event_id='A/e2'`, []byte(`{"author":{"name":"synthetic-other-speaker"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE occurrences SET ordinal=999 WHERE event_id='A/e2'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	h, err := StoreManifestSHA(context.Background(), out)
	if err != nil {
		t.Fatal(err)
	}
	if h == m.StoreManifestSHA256 {
		t.Fatal("fixture did not change store hash")
	}
	m.StoreManifestSHA256 = h
	p := f.out("candidate.json")
	solWriteManifest(t, p, m)
	rep, err := Verify(context.Background(), VerifyRequest{StoreDir: out, ManifestPath: p, SnapshotPath: f.snap, ExpectSnapshotSHA: f.snapSHA, ScopeFile: f.dev})
	if err == nil {
		t.Fatalf("changed verbatim rows verify against original snapshot: %+v", rep)
	}
}

func TestSolProjectionScopeGeneratorUsesReaderIDRules(t *testing.T) {
	for _, id := range []string{"bad\u0000id", "bad\u00a0id"} {
		t.Run(strings.ReplaceAll(id, "\x00", "NUL"), func(t *testing.T) {
			dir := t.TempDir()
			p := writeSplitManifest(t, dir, [2]any{"dev", []string{id}})
			out := filepath.Join(dir, "scope")
			rep, err := GenerateScopes(context.Background(), ScopeRequest{SplitManifest: p, OutDir: out, Splits: []string{"dev"}})
			if err != nil {
				return
			}
			_, readErr := ReadScope(filepath.Join(out, "dev.ids"))
			if readErr != nil {
				t.Fatalf("generator reports %s for scope its reader refuses: %v", rep.Status, readErr)
			}
		})
	}
}
