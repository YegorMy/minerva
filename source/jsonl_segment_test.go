package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestJSONLSegmentPreservesBoundariesAndAuditsEarlierBytes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "session.jsonl")
	base := append(bytes.Repeat([]byte("a"), 2*int(tailBytes)), '\n')
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(file, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	appendBytes := func(s string) {
		t.Helper()
		f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	capture := func(previous *JSONLPrefix, verify bool, want []byte) JSONLSegment {
		t.Helper()
		files, _, err := SelectSync(context.Background(), file, "codex")
		if err != nil {
			t.Fatal(err)
		}
		got, done, err := files[0].CaptureJSONL(context.Background(), "stable.jsonl", previous, verify)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		if len(want) == 0 {
			if len(got.Snapshot.Files) != 0 {
				t.Fatal("unexpected completed lines")
			}
			return got
		}
		actual, err := os.ReadFile(filepath.Join(got.Snapshot.Root, "stable.jsonl"))
		if err != nil || !bytes.Equal(actual, want) {
			t.Fatal("segment bytes differ", err)
		}
		digest := sha256.Sum256(want)
		if len(got.Snapshot.Files) != 1 || got.Snapshot.Files[0].SHA256 != hex.EncodeToString(digest[:]) {
			t.Fatal("segment digest differs")
		}
		return got
	}
	write(append(bytes.Clone(base), []byte("par")...))
	first := capture(nil, false, base)
	stalled := capture(&first.Prefix, false, nil)
	if stalled.Prefix.End != int64(len(base)) || stalled.Replay {
		t.Fatal("incomplete line advanced checkpoint")
	}
	appendBytes("tial\r\n\n")
	second := capture(&stalled.Prefix, false, []byte("partial\r\n\n"))
	if second.Start != first.Prefix.End || second.Replay {
		t.Fatal("append lost cursor")
	}
	appendBytes("partial\r\n\n")
	third := capture(&second.Prefix, false, []byte("partial\r\n\n"))
	if third.Snapshot.Fingerprint == second.Snapshot.Fingerprint {
		t.Fatal("identical append at another offset aliased")
	}

	// A concurrent append cannot establish the integrity of an old middle byte.
	// A full audit must independently detect it even after another accepted append.
	f, err := os.OpenFile(file, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("z"), 1); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	appendBytes("last\n")
	fast := capture(&third.Prefix, false, []byte("last\n"))
	if fast.Replay {
		t.Fatal("ordinary append unexpectedly replayed the prefix")
	}
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	repaired := capture(&fast.Prefix, true, body)
	if repaired.Start != 0 || !repaired.Replay {
		t.Fatal("audit failed to replay modified prefix")
	}
	if unchanged := capture(&repaired.Prefix, true, nil); unchanged.Replay {
		t.Fatal("replayed the repaired source again")
	}

	write([]byte("short\n"))
	short := capture(&repaired.Prefix, false, []byte("short\n"))
	if !short.Replay || short.Start != 0 {
		t.Fatal("truncation failed to replay")
	}
	if err = os.Rename(file, file+".old"); err != nil {
		t.Fatal(err)
	}
	write([]byte("short\n"))
	if replaced := capture(&short.Prefix, false, []byte("short\n")); !replaced.Replay {
		t.Fatal("replacement retained the old identity")
	}
}

func TestJSONLSegmentChangedTailForcesFullReplay(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	freeze := func(cp *JSONLPrefix) JSONLSegment {
		t.Helper()
		files, _, err := SelectSync(context.Background(), p, "claude")
		if err != nil {
			t.Fatal(err)
		}
		s, close, err := files[0].CaptureJSONL(context.Background(), files[0].Name, cp, false)
		if err != nil {
			t.Fatal(err)
		}
		defer close()
		return s
	}
	if err := os.WriteFile(p, []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	first := freeze(nil)
	if err := os.WriteFile(p, []byte("two\nthree\n"), 0600); err != nil {
		t.Fatal(err)
	}
	replayed := freeze(&first.Prefix)
	if !replayed.Replay || replayed.Start != 0 || replayed.Snapshot.Files[0].Size != 10 {
		t.Fatal("changed boundary was accepted as an append")
	}
}
