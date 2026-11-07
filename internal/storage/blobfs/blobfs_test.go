package blobfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestDurableDomainIsolatedBlob(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "source")
	body := []byte("original evidence")
	if err := os.WriteFile(p, body, 0600); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(body)
	digest := hex.EncodeToString(h[:])
	a, err := s.Put(context.Background(), "private", digest, p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Put(context.Background(), "other", digest, p)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("cross-space deduplication")
	}
	if _, err := s.Put(context.Background(), "private", string(make([]byte, 64)), p); err == nil {
		t.Fatal("accepted invalid digest")
	}
	if err := s.Remove("../../source"); err == nil {
		t.Fatal("accepted traversal")
	}
	if err := s.Remove(a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.root, b)); err != nil {
		t.Fatal("deleted other domain:", err)
	}
}
