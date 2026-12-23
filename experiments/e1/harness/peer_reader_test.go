// Regression probes supplied by Opus for checkpoint 20fa72f.
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/internal/worktest"
	"github.com/YegorMy/minerva/internal/retrieval"
)

func writeExport(t *testing.T, dir string, ids []string, groups [][]fixtureEvent) {
	t.Helper()
	b := artifact.ExportBuild{Suite: artifact.SuiteSynth, SnapshotID: "s1",
		InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: "dbfdb6acd6560996495fb84e479ed88eb4121e681b64e8f99d4727ed4849a3c4"}}
	for i, es := range groups {
		id := ids[i]
		c := artifact.ContextBuild{ContextID: id, FamilyID: "f1"}
		s := artifact.SegmentBuild{SegmentID: id, Canonical: map[string][]byte{}}
		wire := artifact.WireConversation{ConversationID: id, ContextID: id}
		for _, e := range es {
			h := artifact.SHA256Hex([]byte(e.text))
			s.Canonical[h] = []byte(e.text)
			s.Aliases = append(s.Aliases, artifact.Alias{Alias: e.id, EventID: e.id, Revision: 1,
				PartIndex: e.part, SliceEnd: len(e.text), CanonicalTextSHA256: h})
			wire.Events = append(wire.Events, artifact.WireEvent{EventID: e.id, Role: "user", Text: e.text})
		}
		s.WireInput, _ = artifact.MarshalWire(wire)
		c.Segments = []artifact.SegmentBuild{s}
		b.Contexts = append(b.Contexts, c)
	}
	if _, err := artifact.WriteExport(dir, b); err != nil {
		t.Fatal(err)
	}
}

// P2: the same (event, revision, part) legitimately exported in two contexts of one family
// (the artifact package collapses identical tuples across contexts) makes the whole export unreadable.
func TestPeerSharedPartAcrossContexts(t *testing.T) {
	d := filepath.Join(t.TempDir(), "export")
	writeExport(t, d, []string{"c1", "c2"}, [][]fixtureEvent{{{"e1", "Shared text.", 0}}, {{"e1", "Shared text.", 0}}})
	if _, err := artifact.ReadExport(d); err != nil {
		t.Fatalf("artifact accepts it: %v", err)
	}
	if _, err := OpenSnapshot(d); err != nil {
		t.Fatalf("OpenSnapshot rejects a valid export that shares a part between contexts: %v", err)
	}
}

// P2: an arm A/B context absent from the Current snapshot returns empty memory with no error,
// while RawUnits (arm C) errors for the same context.
func TestPeerContextAbsentFromCurrentIsEmptyMemory(t *testing.T) {
	o := readerFixture(t)
	d := filepath.Join(t.TempDir(), "export")
	writeExport(t, d, []string{"c2"}, [][]fixtureEvent{{{"e3", "Different context.", 0}}})
	var err error
	if o.Current, err = OpenSnapshot(d); err != nil {
		t.Fatal(err)
	}
	c, err := ReadArm(o)
	if err != nil {
		t.Fatal(err)
	}
	_, errAB := c.Select([]string{"c1"}, "r0")
	_, errC := o.Current.RawUnits(context.Background(), []string{"c1"}, retrieval.DefaultProjection())
	if !errors.Is(errC, ErrContextUnavailable) || !errors.Is(errAB, ErrContextUnavailable) {
		t.Fatalf("inconsistent: A/B err=%v, C err=%v (A/B silently empty)", errAB, errC)
	}
}

// P3: Select returns pointers/slices into the corpus; a caller edit changes later selections.
func TestPeerSelectAliasesCorpus(t *testing.T) {
	o := readerFixture(t)
	c, err := ReadArm(o)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := c.Select([]string{"c1"}, "r0")
	for _, x := range u {
		x.Derived.Subject = "MUTATED"
		x.Sources[0].Start = 99
	}
	u2, _ := c.Select([]string{"c1"}, "r0")
	for _, x := range u2 {
		if x.Derived.Subject == "MUTATED" || x.Sources[0].Start == 99 {
			t.Fatal("corpus mutated through a returned Unit")
		}
	}
}

// P3: journal.jsonl and RUN.json are read through symlinks.
func TestPeerSymlinkJournalAndRunAccepted(t *testing.T) {
	o := readerFixture(t)
	for _, n := range []string{artifact.WorkDBName, artifact.RunName} {
		p := filepath.Join(o.RunDir, n)
		alt := filepath.Join(t.TempDir(), n)
		if err := os.Rename(p, alt); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(alt, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ReadArm(o); err == nil {
		t.Fatal("ReadArm accepted symlinked RUN.json/journal.jsonl")
	}
}

func rewriteFinished(t *testing.T, o ReadArmOptions, edit func(m map[string]any)) {
	t.Helper()
	b := worktest.Rows(t, o.RunDir)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i, l := range lines {
		var m map[string]any
		json.Unmarshal([]byte(l), &m)
		if m["type"] == artifact.TypeAttemptFinished {
			edit(m)
			lines[i] = string(mustJSON(t, m))
		}
	}
	worktest.Rewrite(t, o.RunDir, []byte(strings.Join(lines, "\n")+"\n"))
}

// P3: terminal rows naming a different provider/model than the freeze are accepted.
func TestPeerForeignModelAccepted(t *testing.T) {
	o := readerFixture(t)
	rewriteFinished(t, o, func(m map[string]any) { m["provider"], m["model"] = "other", "other-model" })
	if _, err := ReadArm(o); err == nil {
		t.Fatal("bundle from a different provider/model than the freeze accepted")
	}
}

// P3: a later dangling start for one task makes the whole arm unreadable instead of
// marking only that task incomplete (other accepted bundles are lost).
func TestPeerDanglingBlocksWholeArm(t *testing.T) {
	o := readerFixture(t)
	st, _ := artifact.ReadJournal(o.RunDir)
	var s artifact.AttemptStarted
	for _, id := range st.Order {
		s = st.Tasks[id].Started[0]
		break
	}
	s.AttemptID = "extra-attempt"
	j := worktest.Open(t, o.RunDir)
	if err := j.Start(s.TaskID, s.AttemptID, 0, s); err != nil {
		t.Fatal(err)
	}
	j.Close()
	c, err := ReadArm(o)
	if err == nil || !errors.Is(err, ErrIncomplete) || c != nil {
		t.Fatalf("got %v", err)
	}
	// Intentional finalized-run barrier; the frozen schedule stays unrun, not empty/scored.
}
