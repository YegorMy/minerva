package app

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

func Identity(prefix string, fields ...string) string {
	b, _ := json.Marshal(fields)
	h := sha256.Sum256(b)
	return prefix + "_" + hex.EncodeToString(h[:])
}

func NewID(prefix string) string {
	var b [16]byte
	// crypto/rand.Read cannot fail on supported Go platforms.
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
