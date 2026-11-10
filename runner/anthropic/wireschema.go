package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strings"
)

// The wire schema is DERIVED from the semantic schema (the one Run validates locally and
// fingerprints) by a pure, deterministic function of its bytes and the adapter version; it is
// never fingerprinted or validated against separately. Anthropic structured outputs reject
// several JSON Schema constraints with HTTP 400. Those constraints are removed from the wire
// schema and described to the model in the node's description instead, as the official SDKs
// do, e.g. "{maxLength: 2000}". The runner still enforces the original schema on the output.
// Shapes that cannot be expressed (an object that does not say additionalProperties:false,
// references, unknown keywords) are refused locally, before any request.

var errSchemaIncompatible = errors.New("schema cannot be used as an Anthropic structured output")

func incompatible(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errSchemaIncompatible}, a...)...)
}

// droppedKeywords have no wire equivalent; the value is moved into the description.
var droppedKeywords = map[string]bool{
	"minLength": true, "maxLength": true, "maxItems": true, "minimum": true, "maximum": true,
	"exclusiveMinimum": true, "exclusiveMaximum": true, "multipleOf": true, "pattern": true,
}

var supportedFormats = map[string]bool{"date-time": true, "time": true, "date": true, "duration": true,
	"email": true, "hostname": true, "uri": true, "ipv4": true, "ipv6": true, "uuid": true}

var passKeywords = map[string]bool{"type": true, "properties": true, "required": true, "additionalProperties": true,
	"items": true, "enum": true, "const": true, "title": true, "description": true, "$schema": true, "$comment": true}

// WireSchema returns the schema sent to the provider for a semantic schema, as compact JSON
// with sorted keys. Numbers keep their exact text.
func WireSchema(schema []byte) ([]byte, error) {
	m, err := wireSchemaMap(schema)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, incompatible("cannot encode")
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func wireSchemaMap(schema []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(schema))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, incompatible("not JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, incompatible("trailing data")
	}
	m, ok := root.(map[string]any)
	if !ok {
		return nil, incompatible("not an object")
	}
	if err := wireNode(m); err != nil {
		return nil, err
	}
	exactNumbers(m)
	return m, nil
}

func isScalar(v any) bool {
	switch v.(type) {
	case string, bool, nil, json.Number:
		return true
	}
	return false
}

func wireNode(n map[string]any) error {
	dropped := map[string]string{}
	isObject := false
	for k, v := range n {
		switch {
		case droppedKeywords[k]:
			dropped[k] = noteValue(v)
			delete(n, k)
		case k == "minItems":
			num, ok := v.(json.Number)
			r, rok := new(big.Rat).SetString(string(num))
			if !ok || !rok {
				return incompatible("minItems is not a number")
			}
			if !r.IsInt() || (r.Cmp(big.NewRat(0, 1)) != 0 && r.Cmp(big.NewRat(1, 1)) != 0) {
				dropped[k] = noteValue(v)
				delete(n, k)
			}
		case k == "format":
			s, ok := v.(string)
			if !ok {
				return incompatible("format is not a string")
			}
			if !supportedFormats[s] {
				dropped[k] = noteValue(v)
				delete(n, k)
			}
		case !passKeywords[k]:
			return incompatible("keyword %q is not supported", truncate(k))
		}
	}
	if d, has := n["description"]; has {
		if _, ok := d.(string); !ok {
			return incompatible("description is not a string")
		}
	}
	switch t := n["type"].(type) {
	case nil:
	case string:
		isObject = t == "object"
	case []any:
		for _, e := range t {
			if s, ok := e.(string); !ok {
				return incompatible("type entries must be strings")
			} else if s == "object" {
				isObject = true
			}
		}
	default:
		return incompatible("type must be a string or an array")
	}
	if props, has := n["properties"]; has {
		isObject = true
		pm, ok := props.(map[string]any)
		if !ok {
			return incompatible("properties is not an object")
		}
		for _, sub := range pm {
			sm, ok := sub.(map[string]any)
			if !ok {
				return incompatible("a property schema is not an object")
			}
			if err := wireNode(sm); err != nil {
				return err
			}
		}
	}
	// An explicit additionalProperties must be exactly false whatever the node's inferred type.
	if ap, has := n["additionalProperties"]; has && ap != false {
		return incompatible("additionalProperties must be false when present")
	}
	if isObject && n["additionalProperties"] != false {
		return incompatible("an object schema must set additionalProperties to false")
	}
	if it, has := n["items"]; has {
		im, ok := it.(map[string]any)
		if !ok {
			return incompatible("items is not an object")
		}
		if err := wireNode(im); err != nil {
			return err
		}
	}
	if e, has := n["enum"]; has {
		a, ok := e.([]any)
		if !ok {
			return incompatible("enum is not an array")
		}
		for _, x := range a {
			if !isScalar(x) {
				return incompatible("enum members must be scalars")
			}
		}
	}
	if c, has := n["const"]; has && !isScalar(c) {
		return incompatible("const must be a scalar")
	}
	if len(dropped) > 0 {
		keys := make([]string, 0, len(dropped))
		for k := range dropped {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + ": " + dropped[k]
		}
		note := "{" + strings.Join(parts, ", ") + "}"
		if d, _ := n["description"].(string); d != "" {
			note = d + " " + note
		}
		n["description"] = note
	}
	return nil
}

func noteValue(v any) string {
	if num, ok := v.(json.Number); ok {
		return string(num)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "?"
	}
	return string(b)
}

func truncate(s string) string {
	if len(s) > 40 {
		return s[:40]
	}
	return s
}

// exactNumbers replaces every json.Number (which the SDK's encoder would emit as a string)
// by a json.RawMessage holding the original number text, so the wire value is byte-identical
// to the schema the fingerprint and the local validator describe. Nothing is rounded.
func exactNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		return json.RawMessage(string(x))
	case map[string]any:
		for k, e := range x {
			x[k] = exactNumbers(e)
		}
	case []any:
		for i, e := range x {
			x[i] = exactNumbers(e)
		}
	}
	return v
}
