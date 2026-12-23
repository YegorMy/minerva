package anthropic_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

// unsupported are the keywords Anthropic structured outputs reject.
var unsupported = []string{"minLength", "maxLength", "maxItems", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "pattern"}

func hasKey(v any, keys ...string) (string, bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			for _, u := range keys {
				if k == u {
					return k, true
				}
			}
			if k2, ok := hasKey(e, keys...); ok {
				return k2, true
			}
		}
	case []any:
		for _, e := range x {
			if k, ok := hasKey(e, keys...); ok {
				return k, true
			}
		}
	}
	return "", false
}

func wireOf(t *testing.T, schema string) string {
	t.Helper()
	out, err := anthropic.WireSchema([]byte(schema))
	if err != nil {
		t.Fatalf("WireSchema: %v", err)
	}
	return string(out)
}

func TestWireSchemaDropsUnsupportedWithDeterministicNote(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"maxLength", `{"type":"string","maxLength":2000}`, `{"description":"{maxLength: 2000}","type":"string"}`},
		{"existing description", `{"type":"string","description":"the verdict","maxLength":16}`, `{"description":"the verdict {maxLength: 16}","type":"string"}`},
		{"sorted keywords", `{"type":"string","minLength":1,"maxLength":120}`, `{"description":"{maxLength: 120, minLength: 1}","type":"string"}`},
		{"maxItems", `{"type":"array","maxItems":8,"items":{"type":"string"}}`, `{"description":"{maxItems: 8}","items":{"type":"string"},"type":"array"}`},
		{"minItems 1 kept", `{"type":"array","minItems":1,"items":{"type":"string"}}`, `{"items":{"type":"string"},"minItems":1,"type":"array"}`},
		{"minItems 0 kept", `{"type":"array","minItems":0,"items":{"type":"string"}}`, `{"items":{"type":"string"},"minItems":0,"type":"array"}`},
		{"minItems 2 dropped", `{"type":"array","minItems":2,"items":{"type":"string"}}`, `{"description":"{minItems: 2}","items":{"type":"string"},"type":"array"}`},
		{"numeric constraints", `{"type":"number","minimum":0,"maximum":1.5,"exclusiveMinimum":0,"exclusiveMaximum":2,"multipleOf":0.25}`,
			`{"description":"{exclusiveMaximum: 2, exclusiveMinimum: 0, maximum: 1.5, minimum: 0, multipleOf: 0.25}","type":"number"}`},
		{"pattern", `{"type":"string","pattern":"^a+$"}`, `{"description":"{pattern: \"^a+$\"}","type":"string"}`},
		{"unsupported format", `{"type":"string","format":"phone"}`, `{"description":"{format: \"phone\"}","type":"string"}`},
		{"supported format kept", `{"type":"string","format":"email"}`, `{"format":"email","type":"string"}`},
		{"enum and required kept", `{"type":"object","additionalProperties":false,"required":["k"],"properties":{"k":{"type":"string","enum":["a","b"]}}}`,
			`{"additionalProperties":false,"properties":{"k":{"enum":["a","b"],"type":"string"}},"required":["k"],"type":"object"}`},
		{"exact big number in the note", `{"type":"string","maxLength":9007199254740993}`, `{"description":"{maxLength: 9007199254740993}","type":"string"}`},
		{"exact number kept in enum", `{"type":"number","enum":[9007199254740993.0,1e-400]}`, `{"enum":[9007199254740993.0,1e-400],"type":"number"}`},
		{"nested", `{"type":"object","additionalProperties":false,"properties":{"a":{"type":"array","maxItems":3,"items":{"type":"string","minLength":1}}}}`,
			`{"additionalProperties":false,"properties":{"a":{"description":"{maxItems: 3}","items":{"description":"{minLength: 1}","type":"string"},"type":"array"}},"type":"object"}`},
	}
	for _, tc := range tests {
		got := wireOf(t, tc.in)
		if got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
		if wireOf(t, tc.in) != got {
			t.Errorf("%s: not deterministic", tc.name)
		}
	}
}

func TestWireSchemaRefusesIncompatibleShapes(t *testing.T) {
	bad := map[string]string{
		"object without additionalProperties":  `{"type":"object","properties":{"a":{"type":"string"}}}`,
		"nested object without it":             `{"type":"object","additionalProperties":false,"properties":{"a":{"type":"object","properties":{}}}}`,
		"additionalProperties true":            `{"type":"object","additionalProperties":true}`,
		"object in array items":                `{"type":"array","items":{"type":"object"}}`,
		"object among type list":               `{"type":["object","null"],"properties":{}}`,
		"external ref":                         `{"$ref":"https://example.com/s.json"}`,
		"internal ref (recursion is possible)": `{"type":"object","additionalProperties":false,"properties":{"n":{"$ref":"#"}}}`,
		"unknown keyword":                      `{"type":"string","x-custom":1}`,
		"complex enum member":                  `{"type":"object","enum":[{"a":1}]}`,
		"not an object":                        `[]`,
	}
	for name, in := range bad {
		if out, err := anthropic.WireSchema([]byte(in)); err == nil {
			t.Errorf("%s accepted: %s", name, out)
		}
	}
}

func TestWireSchemaDoesNotMutateInput(t *testing.T) {
	in := []byte(`{"type":"string","maxLength":5}`)
	cp := string(in)
	wireOf(t, string(in))
	if string(in) != cp {
		t.Fatal("input changed")
	}
}

func readSchema(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const canarySchema = `{"type":"object","properties":{"title":{"type":"string","minLength":1,"maxLength":120},` +
	`"entities":{"type":"array","minItems":1,"maxItems":8,"items":{"type":"object","properties":{"name":{"type":"string","minLength":1},"kind":{"type":"string","enum":["person","place","thing"]},"mentions":{"type":"integer"}},"required":["name","kind","mentions"],"additionalProperties":false}},` +
	`"confidence":{"type":"number"},"complete":{"type":"boolean"}},"required":["title","entities","confidence","complete"],"additionalProperties":false}`

// The smoke canary and the real G3 schemas reach the wire without any unsupported keyword.
func TestRealSchemasTransformAndReachTheWire(t *testing.T) {
	schemas := map[string]string{
		"canary nested_schema": canarySchema,
		"g3 judge":             readSchema(t, "../../experiments/g3/judge/schema.json"),
		"g3 answer":            readSchema(t, "../../experiments/g3/answer/schema.json"),
	}
	for name, s := range schemas {
		var wire any
		if err := json.Unmarshal([]byte(wireOf(t, s)), &wire); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if k, bad := hasKey(wire, unsupported...); bad {
			t.Errorf("%s: wire schema still has %q", name, k)
		}
		f := okFake(t)
		req := request()
		req.Schema = []byte(s)
		newBackend(t, f).Generate(t.Context(), req)
		if f.posts.Load() != 1 {
			t.Fatalf("%s: posts %d", name, f.posts.Load())
		}
		var body struct {
			OutputConfig struct {
				Format struct {
					Schema any `json:"schema"`
				} `json:"format"`
			} `json:"output_config"`
		}
		if err := json.Unmarshal(f.last(t).Body, &body); err != nil {
			t.Fatal(err)
		}
		if k, bad := hasKey(body.OutputConfig.Format.Schema, unsupported...); bad {
			t.Errorf("%s: captured request carries %q", name, k)
		}
	}
	// the judge's limits survive as documentation for the model
	if w := wireOf(t, schemas["g3 judge"]); !strings.Contains(w, "{maxLength: 2000}") || !strings.Contains(w, "{maxLength: 16}") {
		t.Errorf("judge note missing: %s", w)
	}
}

// Local validation still enforces the ORIGINAL schema although the wire schema lacks the bound.
func TestLocalValidationUsesTheOriginalSchema(t *testing.T) {
	judge := readSchema(t, "../../experiments/g3/judge/schema.json")
	long := `{"explanation":"fine","verdict":"` + strings.Repeat("x", 17) + `"}`
	f := newFake(t, replier(200, message("end_turn", usage(10, 5, 0, 0), text(long))))
	req := request()
	req.Schema = []byte(judge)
	res := runCtx(t, t.Context(), newBackend(t, f), req)
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeSchemaViolation {
		t.Fatalf("%s/%s: a 17-char verdict violates maxLength 16", res.Status, res.ErrorCode)
	}
	if strings.Contains(string(f.last(t).Body), `"maxLength"`) {
		t.Fatal("wire schema carried maxLength")
	}
	ok := `{"explanation":"fine","verdict":"yes"}`
	f2 := newFake(t, replier(200, message("end_turn", usage(10, 5, 0, 0), text(ok))))
	if res := runCtx(t, t.Context(), newBackend(t, f2), req); res.Status != runner.StatusOK {
		t.Fatalf("%s/%s", res.Status, res.ErrorCode)
	}
}

// Incompatible shapes are refused locally: nothing is sent, so the billing is proven free.
func TestIncompatibleSchemaRefusedBeforeAnyPost(t *testing.T) {
	for name, schema := range map[string]string{
		"object without additionalProperties": `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`,
		"additionalProperties true":           `{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":true}`,
		"nested object without it":            `{"type":"object","additionalProperties":false,"properties":{"o":{"type":"object","properties":{}}}}`,
	} {
		f := okFake(t)
		req := request()
		req.Schema = []byte(schema)
		res := runCtx(t, t.Context(), newBackend(t, f), req)
		if f.posts.Load() != 0 {
			t.Errorf("%s: %d posts", name, f.posts.Load())
		}
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeUnsupported {
			t.Errorf("%s: %s/%s", name, res.Status, res.ErrorCode)
		}
		if !eq(res.Usage.ProviderRequests, 0) || certainty(res) != runner.BillingFreeProven || evidence(res) != runner.EvidenceNoRequest {
			t.Errorf("%s: requests=%v billing=%+v", name, res.Usage.ProviderRequests, res.Usage.Billing)
		}
	}
	// keywords outside the runner's subset never get as far as the backend
	f := okFake(t)
	req := request()
	req.Schema = []byte(`{"type":"object","additionalProperties":false,"properties":{"a":{"$ref":"#/x"}}}`)
	if _, err := runner.Run(t.Context(), newBackend(t, f), req); err == nil || f.posts.Load() != 0 {
		t.Fatalf("err=%v posts=%d", err, f.posts.Load())
	}
	// ...and a direct Generate call refuses them too
	c := newBackend(t, f).Generate(t.Context(), req)
	if c.Status != runner.StatusFailed || f.posts.Load() != 0 {
		t.Fatalf("direct Generate: %s posts=%d", c.Status, f.posts.Load())
	}
}

// The wire schema is derived, never fingerprinted: the semantic schema is, constraints included.
func TestFingerprintCoversTheSemanticSchemaOnly(t *testing.T) {
	f := okFake(t)
	b := newBackend(t, f)
	r1, r2 := request(), request()
	r1.Schema = []byte(`{"type":"object","properties":{"s":{"type":"string","maxLength":16}},"additionalProperties":false}`)
	r2.Schema = []byte(`{"type":"object","properties":{"s":{"type":"string"}},"additionalProperties":false}`)
	f1, err1 := runner.Fingerprint(r1, b.Profile())
	f2, err2 := runner.Fingerprint(r2, b.Profile())
	if err1 != nil || err2 != nil || f1 == f2 {
		t.Fatalf("a dropped constraint must still change the fingerprint: %v %v", err1, err2)
	}
}
