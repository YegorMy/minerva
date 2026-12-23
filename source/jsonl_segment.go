package source

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/YegorMy/minerva/internal/ownertrace"
)

const tailBytes int64 = 64 << 10
const maxStampOnlyBytes = 512 << 20

var ErrSegmentBudget = errors.New("JSONL replay or append exceeds this pass budget")
var errStampChanged = errors.New("JSONL metadata changed during the prefix check")

// JSONLPrefix identifies all committed bytes up to End (an LF boundary).
// HashState lets subsequent appends extend the full SHA-256 without reading
// old bytes. It may contain a partial hash block and must stay in private storage.
type JSONLPrefix struct {
	FileID     string
	SeenSize   int64
	End        int64
	SHA256     string
	TailSHA256 string
	HashState  []byte
	// PendingStamp identifies an unchanged file with more complete ranges to fetch.
	PendingStamp string `json:",omitempty"`
}

// CanCheckStamp reports whether an entire committed file fits the poll hash budget.
func (p *JSONLPrefix) CanCheckStamp() bool {
	return p != nil && p.PendingStamp == "" && p.End == p.SeenSize && p.End >= 0 && p.End <= maxStampOnlyBytes
}

// JSONLSegment contains only the complete bytes [Start, Prefix.End). A replay
// starts at zero. New files and subsequent empty appends are not replays.
type JSONLSegment struct {
	Snapshot Snapshot
	Start    int64
	Prefix   JSONLPrefix
	Replay   bool
	// Stamp is current only if selection still matches after the last chunk.
	Stamp string
}

type sectionReader struct {
	ctx context.Context
	r   *io.SectionReader
}

func (r sectionReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func digestRange(ctx context.Context, f *os.File, offset, size int64) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, sectionReader{ctx, io.NewSectionReader(f, offset, size)})
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

func tailDigest(ctx context.Context, f *os.File, end int64) (string, error) {
	size := min(tailBytes, end)
	return digestRange(ctx, f, end-size, size)
}

// Claude periodically touches open transcripts. Confirm the whole committed
// file before treating a changed timestamp as a metadata-only update.
func (f SyncFile) matchesStampOnly(ctx context.Context, in *os.File, want string) (bool, error) {
	before, err := in.Stat()
	if err != nil {
		return false, err
	}
	if fileStamp(before) != f.Stamp {
		return false, errStampChanged
	}
	start := time.Now()
	digest, err := digestRange(ctx, in, 0, f.Size)
	elapsed := time.Since(start)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return false, errStampChanged
	}
	if err != nil {
		return false, err
	}
	match := digest == want
	ownertrace.PollStampOnly(ctx, f.Size, elapsed, match)
	after, err := os.Lstat(f.Path)
	if err != nil {
		return false, err
	}
	if fileStamp(after) != f.Stamp {
		return false, errStampChanged
	}
	return match, nil
}

// resumeJSONL validates the saved digest and checks the last committed block.
// Verification reads the entire saved prefix, including changes away from the tail.
func resumeJSONL(ctx context.Context, in *os.File, f SyncFile, id string, prior *JSONLPrefix, verify bool, limit int64) (hash.Hash, int64, error) {
	h := sha256.New()
	if prior == nil || prior.FileID != id || prior.End < 0 || prior.End > prior.SeenSize || prior.SeenSize > f.Size {
		return h, 0, nil
	}
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(prior.HashState); err != nil || hex.EncodeToString(h.Sum(nil)) != prior.SHA256 {
		return sha256.New(), 0, nil
	}
	if !verify && prior.CanCheckStamp() && prior.End == f.Size {
		match, err := f.matchesStampOnly(ctx, in, prior.SHA256)
		if err != nil {
			return nil, 0, err
		}
		if !match {
			return sha256.New(), 0, nil
		}
		return h, prior.End, nil
	}
	var digest, want string
	var err error
	if verify || f.Size == prior.SeenSize && prior.PendingStamp != f.Stamp {
		// A changed same-size file requires a full prefix check. Replay it in
		// bounded portions when verifying the old prefix would exceed the poll budget.
		if !verify && prior.End > limit {
			return sha256.New(), 0, nil
		}
		digest, err = digestRange(ctx, in, 0, prior.End)
		want = prior.SHA256
	} else {
		digest, err = tailDigest(ctx, in, prior.End)
		want = prior.TailSHA256
	}
	if err != nil {
		return nil, 0, err
	}
	if digest != want {
		return sha256.New(), 0, nil
	}
	return h, prior.End, nil
}

// CaptureJSONL freezes a base or append segment of one selected JSONL. A caller
// must publish Prefix only after the segment and corresponding records commit.
func (f SyncFile) CaptureJSONL(ctx context.Context, name string, prior *JSONLPrefix, verify bool) (JSONLSegment, func(), error) {
	return f.CaptureJSONLBounded(ctx, name, prior, verify, maxCaptureBytes)
}

// CaptureJSONLBounded freezes at most limit bytes, ending at a complete line.
func (f SyncFile) CaptureJSONLBounded(ctx context.Context, name string, prior *JSONLPrefix, verify bool, limit int64) (JSONLSegment, func(), error) {
	root, cleanup, err := captureRoot(f.root)
	if err != nil {
		return JSONLSegment{}, nil, err
	}
	progress := Progress{Phase: Capturing, File: name, FilesTotal: 1}
	if prior == nil {
		progress.BytesTotal = f.Size
	}
	ReportProgress(ctx, progress)
	one := withByteProgress(ctx, func(bytes int64) { progress.BytesDone = bytes; ReportProgress(ctx, progress) })
	segment, err := f.jsonlInto(one, root, name, prior, verify, limit)
	if err != nil {
		cleanup()
		return JSONLSegment{}, nil, err
	}
	progress.FilesDone = 1
	progress.BytesTotal = segment.Prefix.End - segment.Start
	ReportProgress(ctx, progress)
	return segment, cleanup, nil
}

func (f SyncFile) jsonlInto(ctx context.Context, root, name string, prior *JSONLPrefix, verify bool, limit int64) (JSONLSegment, error) {
	var result JSONLSegment
	if f.root == "" || f.sqlite || !strings.EqualFold(filepath.Ext(f.Path), ".jsonl") || !filepath.IsLocal(name) {
		return result, errors.New("expected one selected JSONL and a local label")
	}
	if f.Size < 0 || f.Size > maxCaptureBytes {
		return result, errors.New("capture size limit exceeded")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	before, err := os.Lstat(f.Path)
	if err != nil || !before.Mode().IsRegular() || before.Size() < f.Size {
		return result, errors.New("JSONL changed before capture")
	}
	in, err := os.Open(f.Path)
	if err != nil {
		return result, errors.New("cannot open selected JSONL")
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !os.SameFile(before, info) {
		return result, errors.New("JSONL changed during open")
	}
	st := before.Sys().(*syscall.Stat_t)
	id := fmt.Sprintf("%d/%d", st.Dev, st.Ino)
	if !strings.HasPrefix(f.Stamp, id+"/") {
		return result, errors.New("JSONL was replaced after selection")
	}
	if limit <= 0 {
		return result, ErrSegmentBudget
	}
	if prior != nil && prior.PendingStamp == f.Stamp && before.Size() == f.Size && fileStamp(before) != f.Stamp {
		return result, errors.New("JSONL changed before resuming capture")
	}
	prefixHash, start, err := resumeJSONL(ctx, in, f, id, prior, verify, limit)
	if errors.Is(err, errStampChanged) {
		// Nothing was captured. Preserve even the old tail hash and leave Stamp
		// empty so the next poll verifies the file it actually observes.
		return JSONLSegment{Start: prior.End, Prefix: *prior, Snapshot: Snapshot{Root: root}}, nil
	}
	if err != nil {
		return result, err
	}
	stop := start + min(limit, f.Size-start)
	end, err := completeRange(ctx, in, start, stop)
	if err != nil {
		return result, err
	}
	if end == start && stop < f.Size {
		// Even a single line will not fit. Keep the last committed cursor.
		return result, ErrSegmentBudget
	}
	result, err = freezeJSONL(ctx, in, root, name, start, end, prefixHash)
	if err != nil {
		return JSONLSegment{}, err
	}
	after, err := os.Lstat(f.Path)
	if err != nil || !os.SameFile(before, after) || after.Size() < end {
		return JSONLSegment{}, errors.New("JSONL changed during capture")
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		// While a writer was active, verify the exact byte range we will attest.
		// A nightly check or full replay attests the complete prefix.
		verifyFrom := start
		want := ""
		if verify || start == 0 || prior != nil && f.Size == prior.SeenSize && prior.PendingStamp != f.Stamp {
			verifyFrom, want = 0, result.Prefix.SHA256
		} else if len(result.Snapshot.Files) != 0 {
			want = result.Snapshot.Files[0].SHA256
		}
		if want != "" {
			got, err := digestRange(ctx, in, verifyFrom, end-verifyFrom)
			if err != nil {
				return JSONLSegment{}, err
			}
			if got != want {
				return JSONLSegment{}, errors.New("JSONL bytes changed during capture")
			}
		}
		if start > 0 {
			got, err := tailDigest(ctx, in, start)
			if err != nil {
				return JSONLSegment{}, err
			}
			if got != prior.TailSHA256 {
				return JSONLSegment{}, errors.New("JSONL prefix changed during capture")
			}
		}
	}
	if stop < f.Size {
		result.Prefix.PendingStamp = f.Stamp
	} else if fileStamp(after) == f.Stamp {
		result.Stamp = f.Stamp
	}
	result.Prefix.FileID, result.Prefix.SeenSize = id, f.Size
	result.Replay = prior != nil && (id != prior.FileID || f.Size < prior.SeenSize || start < prior.End)
	return result, nil
}

func freezeJSONL(ctx context.Context, in *os.File, root, name string, start, end int64, prefixHash hash.Hash) (JSONLSegment, error) {
	result := JSONLSegment{Start: start, Snapshot: Snapshot{Root: root}, Prefix: JSONLPrefix{End: end}}
	var copied int64
	if end > start {
		dst := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return result, err
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return result, err
		}
		segmentHash := prefixHash
		var dstWriter io.Writer = io.MultiWriter(out, prefixHash)
		if start > 0 {
			segmentHash = sha256.New()
			dstWriter = io.MultiWriter(out, prefixHash, segmentHash)
		}
		rd := sectionReader{ctx, io.NewSectionReader(in, start, end-start)}
		buf := make([]byte, 128<<10)
		var last byte
		for copied < end-start {
			n, e := rd.Read(buf)
			if n > 0 {
				last = buf[n-1]
				if _, err = dstWriter.Write(buf[:n]); err != nil {
					break
				}
				copied += int64(n)
				reportBytes(ctx, copied)
			}
			if e != nil {
				if e != io.EOF || copied != end-start {
					err = e
				}
				break
			}
		}
		if err == nil && last != '\n' {
			err = errors.New("JSONL segment must end at LF")
		}
		if err == nil {
			err = out.Sync()
		}
		closeErr := out.Close()
		if err != nil || closeErr != nil {
			return result, errors.Join(err, closeErr)
		}
		result.Snapshot.Files = []File{{Path: name, SHA256: hex.EncodeToString(segmentHash.Sum(nil)), Size: end - start}}
	}
	result.Snapshot.Fingerprint = fileFingerprint(result.Snapshot.Files)
	result.Prefix.SHA256 = hex.EncodeToString(prefixHash.Sum(nil))
	if start > 0 {
		h := sha256.New()
		fmt.Fprintf(h, "jsonl-segment/1\x00%s\x00%d\x00%s", name, start, result.Prefix.SHA256)
		result.Snapshot.Fingerprint = hex.EncodeToString(h.Sum(nil))
	}
	var err error
	result.Prefix.HashState, err = prefixHash.(encoding.BinaryMarshaler).MarshalBinary()
	if err == nil {
		result.Prefix.TailSHA256, err = tailDigest(ctx, in, end)
	}
	return result, err
}
