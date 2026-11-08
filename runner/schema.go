package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Schema limits. They bound the work done on untrusted schemas and model output.
const (
	MaxSchemaBytes  = 64 << 10
	MaxSchemaDepth  = 32
	MaxPayloadDepth = 64
	maxNumberText   = 64
	maxExponent     = 1000
	maxBound        = 1 << 30
)

// Schema is a compiled schema in the supported subset of JSON Schema 2020-12.
//
// Supported keywords: type (object, array, string, number, integer, boolean, null; one
// string or an array of strings), properties, required, additionalProperties (boolean only),
// items (one schema), enum (string, number, boolean and null literals), minItems, maxItems,
// minLength and maxLength (counted in runes). title, description, $schema and $comment are
// accepted and ignored. Every other keyword, including $ref, $defs, anyOf, oneOf, allOf,
// pattern, format and const, makes the schema unsupported. Properties absent from
// "properties" are unconstrained unless additionalProperties is false. Duplicate object keys
// in a payload are not detected (the last one wins).
type Schema struct {
	root      *node
	canonical []byte
}

type node struct {
	types     []string
	props     map[string]*node
	propNames []string
	required  []string
	noAddl    bool
	items     *node
	enum      []any
	hasEnum   bool
	minItems  int
	maxItems  int
	minLength int
	maxLength int
}

var ignoredKeywords = map[string]bool{"title": true, "description": true, "$schema": true, "$comment": true}

func schemaErr(kind error, format string, a ...any) error {
	return fmt.Errorf("runner: schema: "+format+": %w", append(a, kind)...)
}

// checkDepth rejects values nested deeper than max and reports trailing data / emptiness
// cheaply, without decoding.
func checkDepth(b []byte, max int) bool {
	depth := 0
	inStr, esc := false, false
	for _, c := range b {
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '[', '{':
			depth++
			if depth > max {
				return false
			}
		case ']', '}':
			depth--
		}
	}
	return true
}

// decodeOne decodes exactly one JSON value with numbers kept as json.Number.
func decodeOne(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, io.ErrUnexpectedEOF
	}
	return v, nil
}

// CompileSchema parses and checks a schema. Errors wrap ErrInvalid (malformed) or
// ErrUnsupported (valid JSON Schema outside the subset).
func CompileSchema(raw []byte) (*Schema, error) {
	if len(raw) == 0 {
		return nil, schemaErr(ErrInvalid, "empty")
	}
	if len(raw) > MaxSchemaBytes {
		return nil, schemaErr(ErrInvalid, "exceeds %d bytes", MaxSchemaBytes)
	}
	if !checkDepth(raw, MaxSchemaDepth) {
		return nil, schemaErr(ErrInvalid, "nesting deeper than %d", MaxSchemaDepth)
	}
	if ValidateStrictJSON(raw, MaxSchemaDepth) != nil {
		return nil, schemaErr(ErrInvalid, "not strict JSON (duplicate member, bad UTF-8 or surrogate, or trailing data)")
	}
	v, err := decodeOne(raw)
	if err != nil {
		return nil, schemaErr(ErrInvalid, "not exactly one JSON value")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, schemaErr(ErrUnsupported, "root must be a JSON object")
	}
	n, err := compileNode(obj)
	if err != nil {
		return nil, err
	}
	canon, err := canonicalJSON(v)
	if err != nil {
		return nil, schemaErr(ErrInvalid, "cannot canonicalise")
	}
	return &Schema{root: n, canonical: canon}, nil
}

// Canonical returns a deterministic encoding of the schema (object keys sorted).
func (s *Schema) Canonical() []byte { return append([]byte(nil), s.canonical...) }

func canonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

var validTypes = map[string]bool{"object": true, "array": true, "string": true, "number": true, "integer": true, "boolean": true, "null": true}

func parseBound(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	r, ok := ratOf(string(num))
	if !ok || !r.IsInt() || r.Sign() < 0 || r.Num().Cmp(big.NewInt(maxBound)) > 0 {
		return 0, false
	}
	return int(r.Num().Int64()), true
}

func compileNode(obj map[string]any) (*node, error) {
	n := &node{minItems: -1, maxItems: -1, minLength: -1, maxLength: -1}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := obj[k]
		switch k {
		case "title", "description", "$schema", "$comment":
			// ignored
		case "type":
			switch t := v.(type) {
			case string:
				n.types = []string{t}
			case []any:
				if len(t) == 0 {
					return nil, schemaErr(ErrInvalid, "type array is empty")
				}
				for _, e := range t {
					s, ok := e.(string)
					if !ok {
						return nil, schemaErr(ErrInvalid, "type entries must be strings")
					}
					n.types = append(n.types, s)
				}
			default:
				return nil, schemaErr(ErrInvalid, "type must be a string or array of strings")
			}
			seen := map[string]bool{}
			for _, t := range n.types {
				if !validTypes[t] || seen[t] {
					return nil, schemaErr(ErrInvalid, "unknown or duplicate type")
				}
				seen[t] = true
			}
		case "properties":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, schemaErr(ErrInvalid, "properties must be an object")
			}
			if len(m) > 256 {
				return nil, schemaErr(ErrInvalid, "too many properties")
			}
			n.props = make(map[string]*node, len(m))
			for name, sub := range m {
				so, ok := sub.(map[string]any)
				if !ok {
					return nil, schemaErr(ErrUnsupported, "property schemas must be objects")
				}
				c, err := compileNode(so)
				if err != nil {
					return nil, err
				}
				n.props[name] = c
				n.propNames = append(n.propNames, name)
			}
			sort.Strings(n.propNames)
		case "required":
			a, ok := v.([]any)
			if !ok {
				return nil, schemaErr(ErrInvalid, "required must be an array")
			}
			seen := map[string]bool{}
			for _, e := range a {
				s, ok := e.(string)
				if !ok || seen[s] {
					return nil, schemaErr(ErrInvalid, "required must hold unique strings")
				}
				seen[s] = true
				n.required = append(n.required, s)
			}
			sort.Strings(n.required)
		case "additionalProperties":
			b, ok := v.(bool)
			if !ok {
				return nil, schemaErr(ErrUnsupported, "additionalProperties supports booleans only")
			}
			n.noAddl = !b
		case "items":
			so, ok := v.(map[string]any)
			if !ok {
				return nil, schemaErr(ErrUnsupported, "items must be a single schema object")
			}
			c, err := compileNode(so)
			if err != nil {
				return nil, err
			}
			n.items = c
		case "enum":
			a, ok := v.([]any)
			if !ok || len(a) == 0 || len(a) > 256 {
				return nil, schemaErr(ErrInvalid, "enum must be a non-empty array of at most 256 literals")
			}
			for _, e := range a {
				switch x := e.(type) {
				case string, bool, nil:
				case json.Number:
					if _, ok := ratOf(string(x)); !ok {
						return nil, schemaErr(ErrInvalid, "enum number is not representable")
					}
				default:
					return nil, schemaErr(ErrUnsupported, "enum literals must be string, number, boolean or null")
				}
			}
			n.enum, n.hasEnum = a, true
		case "minItems", "maxItems", "minLength", "maxLength":
			b, ok := parseBound(v)
			if !ok {
				return nil, schemaErr(ErrInvalid, "%s must be a non-negative integer", k)
			}
			switch k {
			case "minItems":
				n.minItems = b
			case "maxItems":
				n.maxItems = b
			case "minLength":
				n.minLength = b
			default:
				n.maxLength = b
			}
		default:
			return nil, schemaErr(ErrUnsupported, "keyword %q is not in the supported subset", truncateRunes(k, 40))
		}
	}
	if (n.minItems >= 0 && n.maxItems >= 0 && n.minItems > n.maxItems) || (n.minLength >= 0 && n.maxLength >= 0 && n.minLength > n.maxLength) {
		return nil, schemaErr(ErrInvalid, "minimum exceeds maximum")
	}
	return n, nil
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// ratOf parses a JSON number exactly, refusing absurd sizes and exponents.
func ratOf(s string) (*big.Rat, bool) {
	if len(s) == 0 || len(s) > maxNumberText {
		return nil, false
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.Atoi(s[i+1:])
		if err != nil || e > maxExponent || e < -maxExponent {
			return nil, false
		}
	}
	return new(big.Rat).SetString(s)
}

// violation describes a failed check. Detail never contains payload text: paths use only
// array indexes and property names declared by the schema.
type violation struct{ detail string }

func (n *node) check(v any, path string) *violation {
	fail := func(kw string) *violation { return &violation{detail: path + ": " + kw} }
	if n.types != nil {
		ok := false
		for _, t := range n.types {
			if matchesType(v, t) {
				ok = true
				break
			}
		}
		if !ok {
			return fail("type")
		}
	}
	if n.hasEnum {
		ok := false
		for _, e := range n.enum {
			if literalEqual(e, v) {
				ok = true
				break
			}
		}
		if !ok {
			return fail("enum")
		}
	}
	switch x := v.(type) {
	case string:
		l := utf8.RuneCountInString(x)
		if n.minLength >= 0 && l < n.minLength {
			return fail("minLength")
		}
		if n.maxLength >= 0 && l > n.maxLength {
			return fail("maxLength")
		}
	case []any:
		if n.minItems >= 0 && len(x) < n.minItems {
			return fail("minItems")
		}
		if n.maxItems >= 0 && len(x) > n.maxItems {
			return fail("maxItems")
		}
		if n.items != nil {
			for i, e := range x {
				if bad := n.items.check(e, path+"["+strconv.Itoa(i)+"]"); bad != nil {
					return bad
				}
			}
		}
	case map[string]any:
		for _, r := range n.required {
			if _, ok := x[r]; !ok {
				return fail("required")
			}
		}
		if n.noAddl {
			for k := range x {
				if _, ok := n.props[k]; !ok {
					return fail("additionalProperties")
				}
			}
		}
		for _, name := range n.propNames {
			if pv, ok := x[name]; ok {
				if bad := n.props[name].check(pv, path+"."+name); bad != nil {
					return bad
				}
			}
		}
	}
	return nil
}

func matchesType(v any, t string) bool {
	switch t {
	case "null":
		return v == nil
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "number", "integer":
		num, ok := v.(json.Number)
		if !ok {
			return false
		}
		r, ok := ratOf(string(num))
		if !ok {
			return false
		}
		return t == "number" || r.IsInt()
	}
	return false
}

func literalEqual(lit, v any) bool {
	switch l := lit.(type) {
	case nil:
		return v == nil
	case string:
		s, ok := v.(string)
		return ok && s == l
	case bool:
		b, ok := v.(bool)
		return ok && b == l
	case json.Number:
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		a, ok1 := ratOf(string(l))
		b, ok2 := ratOf(string(n))
		return ok1 && ok2 && a.Cmp(b) == 0
	}
	return false
}

// Validate checks content against the schema. content must be strict JSON (see
// ValidateStrictJSON: one value, no duplicate members, valid UTF-8, JSON whitespace only), at
// most maxBytes bytes BEFORE any trimming, at most MaxPayloadDepth deep; the normalised
// payload must also fit maxBytes. On success it returns the normalised payload (object keys
// sorted, numbers kept as written). On failure the error code is malformed_json,
// output_too_large or schema_violation and detail holds no payload text.
func (s *Schema) Validate(content []byte, maxBytes int) (payload []byte, code ErrorCode, detail string) {
	if len(content) > maxBytes {
		return nil, CodeOutputTooLarge, "output exceeds the byte limit"
	}
	if len(bytes.Trim(content, " \t\r\n")) == 0 {
		return nil, CodeMalformedJSON, "output is empty"
	}
	if ValidateStrictJSON(content, MaxPayloadDepth) != nil {
		return nil, CodeMalformedJSON, "output is not exactly one strict JSON value"
	}
	v, err := decodeOne(content)
	if err != nil {
		return nil, CodeMalformedJSON, "output is not exactly one JSON value"
	}
	if bad := s.root.check(v, "$"); bad != nil {
		return nil, CodeSchemaViolation, bad.detail
	}
	out, err := canonicalJSON(v)
	if err != nil {
		return nil, CodeMalformedJSON, "output cannot be normalised"
	}
	if len(out) > maxBytes {
		return nil, CodeOutputTooLarge, "normalised output exceeds the byte limit"
	}
	return out, "", ""
}
