// Package blobfs stores private, immutable, content-addressed source artifacts.
package blobfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Store struct{ root string }

func New(root string) (*Store, error) {
	if info, err := os.Lstat(root); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("blob directory must not be a symlink")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(root, 0700); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

func validDigest(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Reference returns the immutable name Put will publish in this space.
func (*Store) Reference(space, digest string) (string, error) {
	if !validDigest(digest) {
		return "", fmt.Errorf("invalid blob digest")
	}
	domain := sha256.Sum256([]byte(space))
	return filepath.ToSlash(filepath.Join(hex.EncodeToString(domain[:]), digest)), nil
}

// Put isolates deduplication by space. It verifies the snapshot digest again,
// fsyncs the body, then promotes it before a database pointer can be committed.
func (s *Store) Put(ctx context.Context, space, digest, input string) (string, error) {
	rel, err := s.Reference(space, digest)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(s.root, filepath.Dir(rel))
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("blob domain must not be a symlink")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	in, err := os.Open(input)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.CreateTemp(dir, ".stage-")
	if err != nil {
		return "", err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	h := sha256.New()
	buf := make([]byte, 128<<10)
	for {
		if err := ctx.Err(); err != nil {
			out.Close()
			return "", err
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, err := io.MultiWriter(out, h).Write(buf[:n]); err != nil {
				out.Close()
				return "", err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			out.Close()
			return "", readErr
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		out.Close()
		return "", fmt.Errorf("snapshot content changed")
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(s.root, rel)); err != nil {
		return "", err
	}
	d, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func (s *Store) Remove(ref string) error {
	parts := strings.Split(ref, "/")
	if len(parts) != 2 || !validDigest(parts[0]) || !validDigest(parts[1]) {
		return fmt.Errorf("invalid blob reference")
	}
	err := os.Remove(filepath.Join(s.root, filepath.FromSlash(ref)))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
