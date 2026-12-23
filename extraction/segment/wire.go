package segment

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// WireFormat names the wire input format (the frozen e1-opus-input-format/1 JSON).
const WireFormat = "e1-opus-input-format/1"

// maxJSONDepth bounds nesting for the strict reader.
const maxJSONDepth = 32

// WireEvent and WireConversation are the model types: the wire is rendered by the pure
// model.RenderWire, which storage also uses to re-render a captured window from the source.
type (
	WireEvent        = model.WireEvent
	WireConversation = model.WireConversation
)

// marshal encodes v as compact JSON without HTML escaping and without a trailing LF.
func marshal(v any) ([]byte, error) { return model.CanonicalWireJSON(v) }

// MarshalWire serialises the conversation (model.RenderWire).
func MarshalWire(c WireConversation) ([]byte, error) { return model.RenderWire(c) }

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
