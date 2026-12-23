package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/ownertrace"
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

func TestSegmentChecksBytesWhenWriterRunsDuringCapture(t *testing.T) {
	for _, editCopied := range []bool{false, true} {
		t.Run(map[bool]string{false: "append", true: "rewrite"}[editCopied], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.jsonl")
			if err := os.WriteFile(path, []byte("base\n"), 0600); err != nil {
				t.Fatal(err)
			}
			selectOne := func() SyncFile {
				t.Helper()
				f, _, err := SelectSync(context.Background(), path, "codex")
				if err != nil {
					t.Fatal(err)
				}
				return f[0]
			}
			file := selectOne()
			base, done, err := file.CaptureJSONL(context.Background(), file.Name, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			done()
			suffix := append(bytes.Repeat([]byte("x"), 320<<10), '\n')
			write := func(data []byte) {
				t.Helper()
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.Write(data); err != nil {
					t.Fatal(err)
				}
				if err = f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			write(suffix)
			file = selectOne()
			touched := false
			ctx := WithProgress(context.Background(), func(pr Progress) {
				if touched || pr.Phase != Capturing || pr.BytesDone == 0 {
					return
				}
				touched = true
				if editCopied {
					f, err := os.OpenFile(path, os.O_WRONLY, 0600)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = f.WriteAt([]byte("y"), base.Prefix.End+1); err != nil {
						t.Fatal(err)
					}
					if err = f.Close(); err != nil {
						t.Fatal(err)
					}
				}
				write([]byte("later\n"))
			})
			seg, done, err := file.CaptureJSONL(ctx, file.Name, &base.Prefix, false)
			if done != nil {
				defer done()
			}
			if !touched || editCopied != (err != nil) {
				t.Fatalf("writer edit=%v touched=%v error=%v", editCopied, touched, err)
			}
			if !editCopied && seg.Prefix.End != base.Prefix.End+int64(len(suffix)) {
				t.Fatal("concurrent append entered earlier segment")
			}
		})
	}
}

func TestJSONLSegmentBudgetAppliesToCapturedRange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(text string) SyncFile {
		t.Helper()
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		files, _, err := SelectSync(context.Background(), p, "codex")
		if err != nil {
			t.Fatal(err)
		}
		return files[0]
	}
	base := write("original record\n")
	if _, _, err := base.CaptureJSONLBounded(context.Background(), base.Name, nil, false, 8); !errors.Is(err, ErrSegmentBudget) {
		t.Fatalf("large base: %v", err)
	}
	full, close, err := base.CaptureJSONL(context.Background(), base.Name, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	close()
	changed := write("original record\na\n")
	appended, close, err := changed.CaptureJSONLBounded(context.Background(), changed.Name, &full.Prefix, false, 8)
	if err != nil {
		t.Fatal(err)
	}
	close()
	if appended.Snapshot.Files[0].Size != 2 {
		t.Fatal("small tail was not admitted")
	}
	rewrite := write("original altered\nb\n")
	if _, _, err := rewrite.CaptureJSONLBounded(context.Background(), rewrite.Name, &full.Prefix, false, 8); !errors.Is(err, ErrSegmentBudget) {
		t.Fatalf("large replay: %v", err)
	}
}

func TestTouchedPrefixLargerThanCaptureBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	body := bytes.Repeat([]byte("abc\n"), int(tailBytes))
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	selectFile := func() SyncFile {
		t.Helper()
		files, _, err := SelectSync(t.Context(), path, "claude")
		if err != nil {
			t.Fatal(err)
		}
		return files[0]
	}
	file := selectFile()
	base, done, err := file.CaptureJSONL(t.Context(), file.Name, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	done()
	const chunk = 4096
	for _, edit := range []bool{false, true} {
		if edit {
			body[len(body)/2] = 'X' // outside both ends of the file
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
		}
		touch := time.Unix(1000, 0)
		if err := os.Chtimes(path, touch, touch); err != nil {
			t.Fatal(err)
		}
		file = selectFile()
		seg, done, err := file.CaptureJSONLBounded(t.Context(), file.Name, &base.Prefix, false, chunk)
		if err != nil {
			t.Fatal(err)
		}
		done()
		if edit {
			if !seg.Replay || seg.Start != 0 || seg.Prefix.End != chunk || seg.Stamp != "" {
				t.Fatal("modified middle did not trigger bounded replay")
			}
		} else if seg.Replay || seg.Start != file.Size || seg.Prefix.SHA256 != base.Prefix.SHA256 || len(seg.Snapshot.Files) != 0 || seg.Stamp != file.Stamp {
			t.Fatal("timestamp change lost a completed cursor")
		}
	}
}

// The hash diagnostic is synchronous, between digest calculation and the final stat.
type afterHash func()

func (f afterHash) Write(p []byte) (int, error) {
	f()
	return len(p), nil
}

func TestStampChangeDuringPrefixHash(t *testing.T) {
	for _, when := range []string{"before", "during"} {
		t.Run(when, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0600); err != nil {
				t.Fatal(err)
			}
			selectFile := func() SyncFile {
				t.Helper()
				files, _, err := SelectSync(t.Context(), path, "claude")
				if err != nil {
					t.Fatal(err)
				}
				return files[0]
			}
			f := selectFile()
			base, done, err := f.CaptureJSONL(t.Context(), f.Name, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			done()
			touch := func(sec int64) {
				t.Helper()
				at := time.Unix(sec, 0)
				if err := os.Chtimes(path, at, at); err != nil {
					t.Fatal(err)
				}
			}
			touch(1000)
			f = selectFile()
			ctx := t.Context()
			if when == "before" {
				touch(2000)
			} else {
				ctx = ownertrace.WithPollLogger(ctx, log.New(afterHash(func() { touch(2000) }), "", 0))
			}
			for _, stable := range []bool{false, true} {
				if stable {
					f = selectFile()
					ctx = t.Context()
				}
				seg, done, err := f.CaptureJSONLBounded(ctx, f.Name, &base.Prefix, false, 4)
				if err != nil {
					t.Fatal(err)
				}
				done()
				if seg.Replay || seg.Start != base.Prefix.End || !reflect.DeepEqual(seg.Prefix, base.Prefix) || len(seg.Snapshot.Files) != 0 {
					t.Fatal("lost the committed cursor or captured a replay")
				}
				if !stable && seg.Stamp != "" || stable && seg.Stamp != f.Stamp {
					t.Fatalf("stable=%t, stamp=%q", stable, seg.Stamp)
				}
			}
		})
	}
}

func TestBoundedJSONLCatchUpAtLineBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	const data = "abc\ndef\n12345\nx\nlast\ntail"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	files, _, err := SelectSync(context.Background(), path, "claude")
	if err != nil {
		t.Fatal(err)
	}
	file := files[0]
	var prefix *JSONLPrefix
	for i, want := range []string{"abc\ndef\n", "12345\nx\n", "last\n", ""} {
		if i == 1 {
			ctx, cancel := context.WithCancel(context.Background())
			ctx = WithProgress(ctx, func(p Progress) {
				if p.BytesDone > 0 {
					cancel()
				}
			})
			_, cleanup, err := file.CaptureJSONLBounded(ctx, file.Name, prefix, false, 8)
			if cleanup != nil {
				cleanup()
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted capture: %v", err)
			}
		}
		seg, done, err := file.CaptureJSONLBounded(context.Background(), file.Name, prefix, false, 8)
		if err != nil {
			t.Fatal(err)
		}
		if want != "" {
			got, err := os.ReadFile(filepath.Join(seg.Snapshot.Root, file.Name))
			if err != nil || string(got) != want {
				t.Fatalf("portion %d: %q %v", i, got, err)
			}
		} else if len(seg.Snapshot.Files) != 0 {
			t.Fatal("uncommitted tail was imported")
		}
		done()
		if (seg.Prefix.PendingStamp != "") != (i < 3) {
			t.Fatal("incorrect catch-up marker", i)
		}
		// Save and reload the same cursor representation used across process restarts.
		raw, err := json.Marshal(seg.Prefix)
		if err != nil {
			t.Fatal(err)
		}
		prefix = new(JSONLPrefix)
		if err = json.Unmarshal(raw, prefix); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(data[:prefix.End]))
		if prefix.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatal("bad committed prefix hash")
		}
	}
}
