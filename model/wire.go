package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

// RFC-014 P2.2a: the wire input of one extraction call (the frozen e1-opus-input-format/1 JSON).
// Rendering is a pure function of source-derived metadata and text, so the storage layer can
// re-render a captured window from authorized source slices and require byte equality, and
// extraction/segment cuts windows with the very same encoder.

// WireEvent is one event in the wire input (user message).
type WireEvent struct {
	EventID string  `json:"event_id"`
	Role    string  `json:"role"`
	Speaker *string `json:"speaker"`
	Time    *string `json:"time"`
	Text    string  `json:"text"`
}

// WireConversation is the user message of one extraction call, fields in this order.
type WireConversation struct {
	ConversationID string      `json:"conversation_id"`
	ContextID      string      `json:"context_id"`
	Events         []WireEvent `json:"events"`
}

// errWireStub marks the not-yet-implemented renderer (red phase of P2.2a).
var errWireStub = errors.New("model: RenderWire not implemented")

// RenderWire serialises the conversation with encoding/json, no HTML escaping, no trailing LF,
// and an empty (not null) event list.
func RenderWire(c WireConversation) ([]byte, error) {
	_ = bytes.TrimSuffix
	_ = json.Marshal
	return nil, errWireStub
}

// WireAlias is the wire event_id of a whole part ("<event>#<revision>/<part>") or of a slice of
// it ("...@<start>-<end>", byte offsets into the whole part).
func WireAlias(eventID string, revision int64, part int, sliced bool, start, end int) string {
	a := eventID + "#" + strconv.FormatInt(revision, 10) + "/" + strconv.Itoa(part)
	if sliced {
		a += "@" + strconv.Itoa(start) + "-" + strconv.Itoa(end)
	}
	return a
}

// WireTime renders an event time for the wire: UTC, RFC 3339 with nanoseconds; nil stays nil.
func WireTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}
