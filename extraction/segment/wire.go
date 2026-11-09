package segment

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"

	"aluna/minerva/runner"
)

// WireFormat names the wire input format (the frozen e1-opus-input-format/1 JSON).
const WireFormat = "e1-opus-input-format/1"

// maxJSONDepth bounds nesting for the strict reader.
const maxJSONDepth = 32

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

// marshal encodes v as compact JSON without HTML escaping and without a trailing LF.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// MarshalWire serialises the conversation with encoding/json, no HTML escaping, no LF.
func MarshalWire(c WireConversation) ([]byte, error) {
	if c.Events == nil {
		c.Events = []WireEvent{}
	}
	return marshal(c)
}

var errWire = errors.New("segmentation: wire is not canonical strict JSON")

// decodeStrict decodes exactly one strict JSON value into v (a pointer to a struct): no
// duplicate keys, no unknown fields, no trailing data, every field present with its exact name.
func decodeStrict(b []byte, v any) error {
	if err := runner.ValidateStrictJSON(b, maxJSONDepth); err != nil {
		return errWire
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errWire
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errWire
	}
	out, err := marshal(v)
	if err != nil {
		return errWire
	}
	var a, c any
	if decodeNumbers(b, &a) != nil || decodeNumbers(out, &c) != nil || !reflect.DeepEqual(a, c) {
		return errWire
	}
	return nil
}

func decodeNumbers(b []byte, v *any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(v)
}
