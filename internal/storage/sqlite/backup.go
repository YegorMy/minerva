package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

const backupVersion = 1
const maxManifestBytes = 16 << 20
const maxManifestEntries = 100000

type backupManifest struct {
	Version int                   `json:"version"`
	Files   map[string]backupFile `json:"files"`
}
type backupFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func (s *Store) Backup(ctx context.Context, auth model.Auth, destination string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return err
	}
	if err := s.authorize(ctx, auth, "", policy.Backup, ""); err != nil {
		return err
	}
	return backupLocked(ctx, s, destination)
}

func backupLocked(ctx context.Context, s *Store, destination string) error {
	dest, err := canonicalPath(destination)
	if err != nil {
		return err
	}
	root, err := canonicalPath(s.root)
	if err != nil {
		return err
	}
	if overlaps(dest, root) {
		return fmt.Errorf("backup destination overlaps data directory")
	}
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("backup destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dest)
	if err := rejectSymlinkPath(parent); err != nil {
		return err
	}
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".alune-backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err = os.Chmod(stage, 0700); err != nil {
		return err
	}
	if err = checkActiveBlobs(ctx, s); err != nil {
		return err
	}
	dbPath := filepath.Join(stage, "minerva.db")
	if _, err = s.db.ExecContext(ctx, "VACUUM INTO ?", dbPath); err != nil {
		return err
	}
	if err = os.Chmod(dbPath, 0600); err != nil {
		return err
	}
	if err = copyRegular(ctx, filepath.Join(root, "deletions.jsonl"), filepath.Join(stage, "deletions.jsonl")); err != nil {
		return err
	}
	var refs []string
	rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT blob FROM artifacts WHERE deleted=0 ORDER BY blob")
	if err != nil {
		return err
	}
	for rows.Next() {
		var ref string
		if err = rows.Scan(&ref); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, ref)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, ref := range refs {
		if !safeBlobRef(ref) {
			return fmt.Errorf("unsafe active blob reference")
		}
		if err = copyRegular(ctx, filepath.Join(root, "blobs", filepath.FromSlash(ref)), filepath.Join(stage, "blobs", filepath.FromSlash(ref))); err != nil {
			return err
		}
		if err = syncParents(filepath.Join(stage, "blobs", filepath.FromSlash(ref)), stage); err != nil {
			return err
		}
	}
	manifest, err := makeManifest(ctx, stage)
	if err != nil {
		return err
	}
	if err = writeJSON(filepath.Join(stage, "manifest.json"), manifest); err != nil {
		return err
	}
	if err = syncDir(stage); err != nil {
		return err
	}
	if err = os.Rename(stage, dest); err != nil {
		return err
	}
	return syncDir(parent)
}

// Restore validates the complete package before substituting the caller-supplied,
// trusted current deletion journal. Journal freshness is an offline caller duty.
func Restore(ctx context.Context, backupDir, destination, currentJournal string) error {
	backup, err := canonicalPath(backupDir)
	if err != nil {
		return err
	}
	dest, err := canonicalPath(destination)
	if err != nil {
		return err
	}
	if overlaps(backup, dest) {
		return fmt.Errorf("restore destination overlaps backup")
	}
	if err = rejectSymlinkPath(backup); err != nil {
		return err
	}
	if err = rejectSymlinkPath(filepath.Dir(dest)); err != nil {
		return err
	}
	if _, err = os.Lstat(dest); err == nil {
		return fmt.Errorf("restore destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if currentJournal == "" {
		return fmt.Errorf("current deletion journal is required")
	}
	if err = rejectSymlinkPath(currentJournal); err != nil {
		return err
	}
	manifest, err := readManifest(backup)
	if err != nil {
		return err
	}
	if err = verifyManifest(ctx, backup, manifest); err != nil {
		return err
	}
	if err = verifySchema(ctx, filepath.Join(backup, "minerva.db")); err != nil {
		return err
	}
	parent := filepath.Dir(dest)
	if err = os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".alune-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err = copyTreePayload(ctx, backup, stage, manifest); err != nil {
		return err
	}
	journalTarget := filepath.Join(stage, "deletions.jsonl")
	if err = os.Remove(journalTarget); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = copyRegular(ctx, currentJournal, journalTarget); err != nil {
		return err
	}
	if err = syncDir(stage); err != nil {
		return err
	}
	blobsRoot := filepath.Join(stage, "blobs")
	if err = os.MkdirAll(blobsRoot, 0700); err != nil {
		return err
	}
	blobs, err := blobfs.New(blobsRoot)
	if err != nil {
		return err
	}
	store, err := Open(ctx, stage, blobs)
	if err != nil {
		return err
	}
	if err = checkActiveBlobs(ctx, store); err != nil {
		store.Close()
		return err
	}
	if err = store.Close(); err != nil {
		return err
	}
	if err = os.Rename(stage, dest); err != nil {
		return err
	}
	return syncDir(parent)
}

func checkActiveBlobs(ctx context.Context, s *Store) error {
	rows, err := s.db.QueryContext(ctx, "SELECT blob,size,digest FROM artifacts WHERE deleted=0")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ref, digest string
		var size int64
		if err = rows.Scan(&ref, &size, &digest); err != nil {
			return err
		}
		if !safeBlobRef(ref) {
			return fmt.Errorf("unsafe blob reference")
		}
		p := filepath.Join(s.root, "blobs", filepath.FromSlash(ref))
		f, e := os.Open(p)
		if e != nil {
			return e
		}
		h := sha256.New()
		n, e := copyContext(ctx, h, f)
		f.Close()
		if e != nil {
			return e
		}
		if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
			return fmt.Errorf("active blob integrity failure")
		}
	}
	return rows.Err()
}

func verifySchema(ctx context.Context, path string) error {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "ro")
	u.RawQuery = q.Encode()
	db, e := sql.Open("sqlite", u.String())
	if e != nil {
		return e
	}
	defer db.Close()
	var v int
	if e = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); e != nil {
		return e
	}
	// The previous schema (v4) is a supported backup source: Open migrates the staged copy.
	if v < 4 || v > migrations.Version {
		return fmt.Errorf("unsupported schema version %d", v)
	}
	var n int
	if e = db.QueryRowContext(ctx, "SELECT count(*) FROM artifacts").Scan(&n); e != nil {
		return e
	}
	var check string
	if e = db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); e != nil {
		return e
	}
	if check != "ok" {
		return fmt.Errorf("SQLite quick_check failed: %s", check)
	}
	rows, e := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if e != nil {
		return e
	}
	defer rows.Close()
	if rows.Next() {
		return fmt.Errorf("SQLite foreign_key_check failed")
	}
	if e = rows.Err(); e != nil {
		return e
	}
	return nil
}
func safeBlobRef(ref string) bool {
	p := strings.Split(ref, "/")
	return len(p) == 2 && len(p[0]) == 64 && len(p[1]) == 64 && hexValid(p[0]) && hexValid(p[1])
}
func hexValid(v string) bool { _, e := hex.DecodeString(v); return e == nil && strings.ToLower(v) == v }
func overlaps(a, b string) bool {
	r, e := filepath.Rel(a, b)
	if e == nil && (r == "." || r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator))) {
		return true
	}
	r, e = filepath.Rel(b, a)
	return e == nil && (r == "." || r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator)))
}
func rejectSymlinkPath(path string) error {
	a, e := filepath.Abs(path)
	if e != nil {
		return e
	}
	// Existing caller-supplied leaves may not be symlinks. Canonical path
	// resolution below makes containment checks operate on the actual target.
	if i, x := os.Lstat(a); x == nil && i.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("symlink path refused")
	} else if x != nil && !errors.Is(x, os.ErrNotExist) {
		return x
	}
	return nil
}
func canonicalPath(path string) (string, error) {
	a, e := filepath.Abs(path)
	if e != nil {
		return "", e
	}
	parent := filepath.Dir(a)
	var tail []string
	for {
		real, x := filepath.EvalSymlinks(parent)
		if x == nil {
			parts := append([]string{real}, tail...)
			parts = append(parts, filepath.Base(a))
			return filepath.Join(parts...), nil
		}
		if !errors.Is(x, os.ErrNotExist) {
			return "", x
		}
		tail = append([]string{filepath.Base(parent)}, tail...)
		next := filepath.Dir(parent)
		if next == parent {
			return "", x
		}
		parent = next
	}
}
func copyRegular(ctx context.Context, src, dst string) error {
	if e := rejectSymlinkPath(src); e != nil {
		return e
	}
	in, e := os.Open(src)
	if e != nil {
		return e
	}
	defer in.Close()
	i, e := in.Stat()
	if e != nil {
		return e
	}
	if !i.Mode().IsRegular() {
		return fmt.Errorf("payload must be regular file")
	}
	if e = os.MkdirAll(filepath.Dir(dst), 0700); e != nil {
		return e
	}
	out, e := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = copyContext(ctx, out, in)
	if e == nil {
		e = out.Sync()
	}
	ce := out.Close()
	if e == nil {
		e = ce
	}
	return e
}
func copyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 128<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, re := src.Read(buf)
		if n > 0 {
			w, we := dst.Write(buf[:n])
			total += int64(w)
			if we != nil {
				return total, we
			}
			if w != n {
				return total, io.ErrShortWrite
			}
		}
		if re == io.EOF {
			return total, nil
		}
		if re != nil {
			return total, re
		}
	}
}
func makeManifest(ctx context.Context, root string) (backupManifest, error) {
	m := backupManifest{Version: backupVersion, Files: map[string]backupFile{}}
	e := filepath.Walk(root, func(p string, i os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		if i.IsDir() {
			return nil
		}
		rel, e := filepath.Rel(root, p)
		if e != nil {
			return e
		}
		if rel == "manifest.json" {
			return nil
		}
		if !i.Mode().IsRegular() {
			return fmt.Errorf("unexpected payload file")
		}
		if len(m.Files) >= maxManifestEntries {
			return fmt.Errorf("too many backup files")
		}
		size, digest, e := hashFile(ctx, p)
		if e != nil {
			return e
		}
		m.Files[filepath.ToSlash(rel)] = backupFile{digest, size}
		return nil
	})
	return m, e
}
func hashFile(ctx context.Context, p string) (int64, string, error) {
	f, e := os.Open(p)
	if e != nil {
		return 0, "", e
	}
	defer f.Close()
	h := sha256.New()
	n, e := copyContext(ctx, h, f)
	return n, hex.EncodeToString(h.Sum(nil)), e
}
func writeJSON(p string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	if len(b)+1 > maxManifestBytes {
		return fmt.Errorf("backup manifest exceeds size limit")
	}
	f, e := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(append(b, '\n'))
	if e == nil {
		e = f.Sync()
	}
	c := f.Close()
	if e == nil {
		e = c
	}
	return e
}
func readManifest(root string) (backupManifest, error) {
	var m backupManifest
	p := filepath.Join(root, "manifest.json")
	if e := rejectSymlinkPath(p); e != nil {
		return m, e
	}
	i, e := os.Stat(p)
	if e != nil {
		return m, e
	}
	if i.Size() > maxManifestBytes {
		return m, fmt.Errorf("backup manifest exceeds size limit")
	}
	b, e := os.ReadFile(p)
	if e != nil {
		return m, e
	}
	e = json.Unmarshal(b, &m)
	if len(b) > maxManifestBytes {
		return m, fmt.Errorf("backup manifest exceeds size limit")
	}
	if e == nil && (m.Version != backupVersion || m.Files == nil || len(m.Files) > maxManifestEntries) {
		e = fmt.Errorf("unsupported or malformed backup manifest")
	}
	if e == nil {
		e = validateManifestPaths(m)
	}
	return m, e
}
func verifyManifest(ctx context.Context, root string, m backupManifest) error {
	seen := map[string]bool{}
	e := filepath.Walk(root, func(p string, i os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		if i.IsDir() {
			rel, e := filepath.Rel(root, p)
			if e != nil {
				return e
			}
			if rel != "." && rel != "blobs" && !strings.HasPrefix(filepath.ToSlash(rel), "blobs/") {
				return fmt.Errorf("unexpected backup directory")
			}
			return nil
		}
		if !i.Mode().IsRegular() {
			return fmt.Errorf("non-regular backup entry")
		}
		rel, e := filepath.Rel(root, p)
		if e != nil {
			return e
		}
		rel = filepath.ToSlash(rel)
		if rel == "manifest.json" {
			return nil
		}
		entry, ok := m.Files[rel]
		if !ok {
			return fmt.Errorf("extra backup payload")
		}
		seen[rel] = true
		size, digest, e := hashFile(ctx, p)
		if e != nil {
			return e
		}
		if size != entry.Size || digest != entry.SHA256 {
			return fmt.Errorf("backup checksum/size mismatch: %s", rel)
		}
		return nil
	})
	if e != nil {
		return e
	}
	if len(seen) != len(m.Files) {
		return fmt.Errorf("missing backup payload")
	}
	return nil
}
func validateManifestPaths(m backupManifest) error {
	if _, ok := m.Files["minerva.db"]; !ok {
		return fmt.Errorf("backup missing database")
	}
	if _, ok := m.Files["deletions.jsonl"]; !ok {
		return fmt.Errorf("backup missing deletion journal")
	}
	for p, v := range m.Files {
		clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
		if p == "" || filepath.IsAbs(p) || clean != p || strings.HasPrefix(p, "../") || p == ".." || v.Size < 0 || len(v.SHA256) != 64 || !hexValid(v.SHA256) {
			return fmt.Errorf("unsafe or malformed manifest entry")
		}
		if p != "minerva.db" && p != "deletions.jsonl" {
			if !strings.HasPrefix(p, "blobs/") || !safeBlobRef(strings.TrimPrefix(p, "blobs/")) {
				return fmt.Errorf("unsafe manifest payload path")
			}
		}
	}
	return nil
}
func copyTreePayload(ctx context.Context, src, dst string, m backupManifest) error {
	keys := make([]string, 0, len(m.Files))
	for k := range m.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k != "minerva.db" && k != "deletions.jsonl" && !strings.HasPrefix(k, "blobs/") {
			return fmt.Errorf("unexpected payload path")
		}
		target := filepath.Join(dst, filepath.FromSlash(k))
		if e := copyRegular(ctx, filepath.Join(src, filepath.FromSlash(k)), target); e != nil {
			return e
		}
		if strings.HasPrefix(k, "blobs/") {
			if e := syncParents(target, dst); e != nil {
				return e
			}
		}
	}
	return nil
}
func syncParents(file, root string) error {
	for p := filepath.Dir(file); ; p = filepath.Dir(p) {
		if err := syncDir(p); err != nil {
			return err
		}
		if p == root {
			break
		}
		if !strings.HasPrefix(p, root+string(os.PathSeparator)) {
			return fmt.Errorf("directory escaped staging root")
		}
	}
	return nil
}
func syncDir(p string) error {
	f, e := os.Open(p)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
