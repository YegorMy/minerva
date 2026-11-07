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

// ConversationID is the deterministic identity of an imported conversation.
func ConversationID(space, provider, origin, conversationKey string) string {
	return Identity("conv", space, provider, origin, conversationKey)
}

// EventID is the deterministic identity of an imported event.
func EventID(space, provider, origin, conversationKey, eventKey string) string {
	return Identity("evt", space, provider, origin, conversationKey, eventKey)
}

// RootContextID is the single root context of a store.
func RootContextID() string { return Identity("ctx", "root") }

// ConversationContextID is the context created for one imported conversation.
func ConversationContextID(conversationID string) string {
	return Identity("ctx", "conversation", conversationID)
}
