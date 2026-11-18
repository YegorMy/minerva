package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	sqlite "modernc.org/sqlite"
)

var maxCaptureBytes int64 = 20 << 30

// Capture freezes the explicitly selected source tree into a private directory.
// It assumes source paths are not maliciously swapped by another process between
// filesystem checks and SQLite opening; ordinary concurrent file changes are
// detected by identity/size/modtime checks. SQLite files use online backup.
// Nested symlinks are reported and skipped, never followed. An explicitly
// selected symlink root is still rejected.
func Capture(ctx context.Context, path, provider string) (Snapshot, func(), error) {
	return capture(ctx, path, provider, false)
}

// CaptureSync freezes only complete JSONL lines or a committed OpenCode database.
// A file with no complete line is left for the next pass.
func CaptureSync(ctx context.Context, path, provider string) (Snapshot, func(), error) {
	return capture(ctx, path, provider, true)
}

// SyncFile is one explicitly selected input. Name is its adapter-relative path.
type SyncFile struct {
	Path, Name, Stamp string
	root              string
	sqlite            bool
	Size              int64
}

type selection struct {
	root     string
	files    []SyncFile
	warnings []Diagnostic
}

func fileStamp(st os.FileInfo) string {
	stat := st.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d/%d/%d/%d", stat.Dev, stat.Ino, st.Size(), st.ModTime().UnixNano())
}

// SelectSync enumerates eligible files using filesystem metadata only.
func SelectSync(ctx context.Context, path, provider string) ([]SyncFile, []Diagnostic, error) {
	s, err := discover(ctx, path, provider, true)
	return s.files, s.warnings, err
}

// Capture freezes only this file, keeping its label across later selections.
func (f SyncFile) Capture(ctx context.Context, name string) (Snapshot, func(), error) {
	f.Name = name
	return freeze(ctx, selection{root: f.root, files: []SyncFile{f}}, true)
}

func capture(ctx context.Context, path, provider string, syncing bool) (Snapshot, func(), error) {
	s, err := discover(ctx, path, provider, syncing)
	if err != nil {
		return Snapshot{}, nil, err
	}
	return freeze(ctx, s, syncing)
}

func discover(ctx context.Context, path, provider string, syncing bool) (selection, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if syncing && provider == "chatgpt" {
		return selection{}, errors.New("sync requires claude, codex, or opencode")
	}
	if provider != "claude" && provider != "codex" && provider != "opencode" && provider != "chatgpt" {
		return selection{}, errors.New("unsupported capture provider")
	}
	if strings.TrimSpace(path) == "" {
		return selection{}, errors.New("empty capture path")
	}
	if err := ctx.Err(); err != nil {
		return selection{}, err
	}
	ReportProgress(ctx, Progress{Phase: Discovering})
	abs, err := filepath.Abs(path)
	if err != nil {
		return selection{}, errors.New("invalid capture path")
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return selection{}, errors.New("capture source unavailable")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return selection{}, errors.New("symlink capture source rejected")
	}

	var files []SyncFile
	var warnings []Diagnostic
	var entries int64
	add := func(src, rel string, explicit bool) error {
		st, e := os.Lstat(src)
		if syncing && !explicit && os.IsNotExist(e) {
			warnings = append(warnings, Diagnostic{Code: "disappeared", File: filepath.ToSlash(rel), Message: "File disappeared during selection."})
			return nil
		}
		if e != nil {
			return errors.New("capture source unavailable")
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return errors.New("unsafe capture entry")
		}
		ext := strings.ToLower(filepath.Ext(rel))
		sqlite := ext == ".db" || ext == ".sqlite" || ext == ".sqlite3"
		allowed := ext == ".jsonl" || sqlite || (explicit && provider == "opencode" && ext == ".json")
		if provider == "chatgpt" {
			allowed = chatGPTConversationFile(filepath.Base(rel))
		}
		if syncing {
			allowed = (provider == "opencode" && sqlite) || (provider != "opencode" && ext == ".jsonl")
			if !allowed && !explicit {
				return nil
			}
		}
		if !allowed {
			return errors.New("unsupported capture file")
		}
		f := SyncFile{Path: src, Name: filepath.Clean(rel), root: abs, sqlite: sqlite, Size: st.Size()}
		if syncing {
			f.Stamp = fileStamp(st)
			if sqlite {
				wal, err := os.Lstat(src + "-wal")
				switch {
				case os.IsNotExist(err):
					f.Stamp += "/no-wal"
				case err != nil || !wal.Mode().IsRegular():
					return errors.New("cannot inspect SQLite WAL")
				default:
					f.Stamp += "/" + fileStamp(wal)
				}
			}
		}
		files = append(files, f)
		ReportProgress(ctx, Progress{Phase: Discovering, FilesDone: int64(len(files)), Entries: entries})
		return nil
	}
	if info.IsDir() {
		err = filepath.WalkDir(abs, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return errors.New("cannot enumerate capture source")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			entries++
			if entries%256 == 0 {
				ReportProgress(ctx, Progress{Phase: Discovering, FilesDone: int64(len(files)), Entries: entries})
			}
			rel, e := filepath.Rel(abs, p)
			if e != nil || !filepath.IsLocal(rel) {
				return errors.New("unsafe capture path")
			}
			if d.Type()&os.ModeSymlink != 0 {
				warnings = append(warnings, Diagnostic{
					Code: "skipped_symlink", File: filepath.ToSlash(rel),
					Message: "Symbolic link skipped; target was not followed or captured.",
				})
				// WalkDir does not descend into symbolic-link directories.
				return nil
			}
			if d.IsDir() {
				return nil
			}
			base := strings.ToLower(filepath.Base(p))
			if provider == "chatgpt" {
				// Official export folders hold unrelated files (chat.html, user.json,
				// images); only conversation JSON is captured.
				if !chatGPTConversationFile(base) {
					return nil
				}
				return add(p, rel, false)
			}
			if strings.HasSuffix(base, "-wal") || strings.HasSuffix(base, "-shm") || strings.HasSuffix(base, ".wal") || strings.HasSuffix(base, ".shm") {
				return nil
			}
			if strings.HasSuffix(base, ".json") || strings.Contains(base, "auth") || strings.Contains(base, "config") || strings.Contains(base, "credential") || strings.Contains(base, "secret") {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(p))
			if ext != ".jsonl" && ext != ".db" && ext != ".sqlite" && ext != ".sqlite3" {
				return nil
			}
			return add(p, rel, false)
		})
	} else {
		entries = 1
		err = add(abs, filepath.Base(abs), true)
	}
	if err != nil {
		return selection{}, err
	}
	if !syncing && len(files) == 0 {
		if len(warnings) > 0 {
			return selection{}, fmt.Errorf("no supported regular source files; %d symbolic links skipped (targets are not followed)", len(warnings))
		}
		return selection{}, errors.New("no supported source files")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	for i := 1; i < len(files); i++ {
		if files[i].Name == files[i-1].Name {
			return selection{}, errors.New("duplicate capture path")
		}
	}

	return selection{abs, files, warnings}, nil
}

func freeze(ctx context.Context, s selection, syncing bool) (Snapshot, func(), error) {
	var empty Snapshot
	abs, files, warnings := s.root, s.files, s.warnings
	root, err := os.MkdirTemp("", "alune-capture-")
	if err != nil {
		return empty, nil, errors.New("cannot create capture directory")
	}
	cleanup := func() { _ = os.RemoveAll(root) }
	if pathContains(abs, root) || pathContains(root, abs) {
		cleanup()
		return empty, nil, errors.New("capture source overlaps temporary directory")
	}
	if err := os.Chmod(root, 0700); err != nil {
		cleanup()
		return empty, nil, errors.New("cannot secure capture directory")
	}

	manifest := make([]File, 0, len(files))
	var total int64
	var totalBytes int64
	for _, f := range files {
		totalBytes += f.Size
	}
	// SQLite's committed WAL may make the backup larger than the main DB file.
	for _, f := range files {
		if f.sqlite {
			totalBytes = 0
			break
		}
	}
	for i, f := range files {
		progress := Progress{Phase: Capturing, File: f.Name, FilesDone: int64(i), FilesTotal: int64(len(files)), BytesDone: total, BytesTotal: totalBytes}
		ReportProgress(ctx, progress)
		fileCtx := withByteProgress(ctx, func(n int64) { progress.BytesDone = total + n; ReportProgress(ctx, progress) })
		if err := ctx.Err(); err != nil {
			cleanup()
			return empty, nil, err
		}
		linkInfo, e := os.Lstat(f.Path)
		if e != nil || !linkInfo.Mode().IsRegular() {
			cleanup()
			return empty, nil, errors.New("unsafe capture entry")
		}
		before, e := os.Stat(f.Path)
		if e != nil {
			cleanup()
			return empty, nil, errors.New("capture source unavailable")
		}
		if !os.SameFile(linkInfo, before) || before.Size() < 0 || before.Size() > maxCaptureBytes-total {
			cleanup()
			return empty, nil, errors.New("capture size limit exceeded")
		}
		dst := filepath.Join(root, f.Name)
		if !filepath.IsLocal(f.Name) {
			cleanup()
			return empty, nil, errors.New("unsafe capture path")
		}
		if e = os.MkdirAll(filepath.Dir(dst), 0700); e != nil {
			cleanup()
			return empty, nil, errors.New("cannot create snapshot path")
		}
		var digest string
		budget := maxCaptureBytes - total
		if f.sqlite {
			digest, e = backupSQLite(fileCtx, f.Path, dst, budget, before)
		} else {
			if syncing {
				// Freeze at most the bytes observed during selection, even if the file grew meanwhile.
				budget = min(budget, f.Size)
			}
			digest, e = copyStable(fileCtx, f.Path, dst, before, budget, syncing)
		}
		if e != nil {
			cleanup()
			return empty, nil, e
		}
		out, e := os.Stat(dst)
		if e != nil || out.Size() > maxCaptureBytes-total {
			cleanup()
			return empty, nil, errors.New("capture size limit exceeded")
		}
		total += out.Size()
		if !syncing || out.Size() > 0 {
			manifest = append(manifest, File{Path: f.Name, SHA256: digest, Size: out.Size()})
		}
		progress.FilesDone = int64(i + 1)
		progress.BytesDone = total
		ReportProgress(ctx, progress)
	}
	h := sha256.New()
	for _, f := range manifest {
		_, _ = fmt.Fprintf(h, "%s\x00%s\n", f.Path, f.SHA256)
	}
	return Snapshot{Root: root, Files: manifest, Fingerprint: hex.EncodeToString(h.Sum(nil)), Warnings: warnings}, cleanup, nil
}

// chatGPTConversationFile matches conversations.json and conversations-<digits>.json.
func chatGPTConversationFile(name string) bool {
	name = strings.ToLower(name)
	if name == "conversations.json" {
		return true
	}
	mid, ok := strings.CutPrefix(name, "conversations-")
	if !ok {
		return false
	}
	mid, ok = strings.CutSuffix(mid, ".json")
	if !ok || mid == "" {
		return false
	}
	for _, c := range mid {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func pathContains(parent, child string) bool {
	r, err := filepath.Rel(parent, child)
	return err == nil && (r == "." || (r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))))
}

func copyStable(ctx context.Context, src, dst string, before os.FileInfo, budget int64, completeLines bool) (string, error) {
	linkInfo, err := os.Lstat(src)
	if err != nil || !linkInfo.Mode().IsRegular() || !os.SameFile(before, linkInfo) {
		return "", errors.New("source changed during capture")
	}
	in, err := os.Open(src)
	if err != nil {
		return "", errors.New("capture source unavailable")
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return "", errors.New("source changed during capture")
	}
	size := before.Size()
	var reader io.Reader = in
	if completeLines {
		size, err = completePrefix(ctx, in, min(size, budget))
		if err != nil {
			return "", err
		}
		reader = io.LimitReader(in, size)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", errors.New("cannot create snapshot file")
	}
	h := sha256.New()
	buf := make([]byte, 128<<10)
	var copied int64
	var last byte
	for {
		if err = ctx.Err(); err != nil {
			_ = out.Close()
			return "", err
		}
		n, re := reader.Read(buf)
		if n > 0 {
			last = buf[n-1]
			copied += int64(n)
			if copied > before.Size() || copied > budget {
				_ = out.Close()
				return "", errors.New("capture size limit exceeded")
			}
			if _, err = io.MultiWriter(out, h).Write(buf[:n]); err != nil {
				_ = out.Close()
				return "", errors.New("snapshot write failed")
			}
			reportBytes(ctx, copied)
		}
		if re == io.EOF {
			break
		}
		if re != nil {
			_ = out.Close()
			return "", errors.New("snapshot read failed")
		}
	}
	if err = out.Sync(); err != nil {
		_ = out.Close()
		return "", errors.New("snapshot write failed")
	}
	if err = out.Close(); err != nil {
		return "", errors.New("snapshot write failed")
	}
	if err = os.Chmod(dst, 0600); err != nil {
		return "", errors.New("cannot secure snapshot file")
	}
	after, err := os.Lstat(src)
	if err != nil || !os.SameFile(before, after) || copied != size || (completeLines && copied > 0 && last != '\n') {
		return "", errors.New("source changed during capture")
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		if !completeLines || after.Size() < size {
			return "", errors.New("source changed during capture")
		}
		// A writer may append while we copy. Accept only if the frozen prefix
		// still matches byte for byte; later lines belong to the next pass.
		check := sha256.New()
		r := io.NewSectionReader(in, 0, size)
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			n, err := r.Read(buf)
			check.Write(buf[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", errors.New("snapshot read failed")
			}
		}
		if !bytes.Equal(h.Sum(nil), check.Sum(nil)) {
			return "", errors.New("source changed during capture")
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Work backwards from the observed file size. A log may grow throughout the pass.
func completePrefix(ctx context.Context, f *os.File, end int64) (int64, error) {
	buf := make([]byte, 32<<10)
	for end > 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n := min(int64(len(buf)), end)
		end -= n
		if _, err := f.ReadAt(buf[:n], end); err != nil {
			return 0, errors.New("source changed during capture")
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			return end + int64(i) + 1, nil
		}
	}
	return 0, nil
}

func backupSQLite(ctx context.Context, src, dst string, budget int64, before os.FileInfo) (string, error) {
	linkInfo, err := os.Lstat(src)
	if err != nil || !linkInfo.Mode().IsRegular() || !os.SameFile(before, linkInfo) {
		return "", errors.New("source changed during capture")
	}
	u := url.URL{Scheme: "file", Path: src}
	sourceDSN := u.String() + "?mode=ro"
	db, err := sql.Open("sqlite", sourceDSN)
	if err != nil {
		return "", errors.New("cannot open SQLite source")
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", errors.New("cannot open SQLite source")
	}
	defer conn.Close()
	openedPath, err := os.Lstat(src)
	if err != nil || !openedPath.Mode().IsRegular() || !os.SameFile(before, openedPath) {
		return "", errors.New("source changed during capture")
	}
	dstURI := (&url.URL{Scheme: "file", Path: dst}).String()
	var b interface {
		Step(int32) (bool, error)
		Finish() error
	}
	err = conn.Raw(func(raw any) error {
		creator, ok := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("SQLite backup unavailable")
		}
		var e error
		b, e = creator.NewBackup(dstURI)
		return e
	})
	if err != nil {
		return "", errors.New("SQLite backup failed")
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = b.Finish()
			return "", err
		}
		// Bound each unit of work without imposing a sleep for every SQLite page.
		// Check the size after every batch (at most 128 SQLite pages of overshoot).
		more, err := b.Step(128)
		if err != nil {
			_ = b.Finish()
			return "", errors.New("SQLite backup failed")
		}
		st, statErr := os.Stat(dst)
		if statErr != nil || st.Size() > budget {
			_ = b.Finish()
			return "", errors.New("capture size limit exceeded")
		}
		reportBytes(ctx, st.Size())
		if sourceNow, sourceErr := os.Lstat(src); sourceErr != nil || !sourceNow.Mode().IsRegular() || !os.SameFile(before, sourceNow) {
			_ = b.Finish()
			return "", errors.New("source changed during capture")
		}
		if !more {
			break
		}
	}
	if err := b.Finish(); err != nil {
		return "", errors.New("SQLite backup failed")
	}
	linkInfo, err = os.Lstat(src)
	if err != nil || !linkInfo.Mode().IsRegular() || !os.SameFile(before, linkInfo) {
		return "", errors.New("source changed during capture")
	}
	if err := os.Chmod(dst, 0600); err != nil {
		return "", errors.New("cannot secure snapshot file")
	}
	f, err := os.Open(dst)
	if err != nil {
		return "", errors.New("cannot read snapshot file")
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 128<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", errors.New("cannot hash snapshot file")
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
