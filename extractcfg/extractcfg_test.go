package extractcfg

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

const (
	promptText = "Extract beliefs from the window."
	schemaText = `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`
)

var fakeProfile = runner.Profile{Kind: "fake", Model: "fm", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}

type fakeEnv struct {
	files map[string]string
	reads []string
	prof  runner.Profile
	perr  error
}

func (f *fakeEnv) env() Env {
	return Env{
		ReadFile: func(p string) ([]byte, error) {
			f.reads = append(f.reads, p)
			s, ok := f.files[p]
			if !ok {
				return nil, errors.New("no such file")
			}
			return []byte(s), nil
		},
		Profile: func(p string) (runner.Profile, error) {
			f.reads = append(f.reads, p)
			return f.prof, f.perr
		},
	}
}

func newEnv() *fakeEnv {
	return &fakeEnv{files: map[string]string{"prompt.txt": promptText, "schema.json": schemaText}, prof: fakeProfile}
}

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

const minimalDoc = `{"version":"extract-config/1","runner_config":"runner.json","prompt_file":"prompt.txt","schema_file":"schema.json","segment_bytes":700,"source_namespace":"ns-1",` +
	`"limits":{"max_input_bytes":4000,"max_output_bytes":8000,"max_output_tokens":1000},"budget":{"mode":"subscription","max_calls_per_work":2}}`

func TestParseMinimalDocumentFillsPinnedDefaults(t *testing.T) {
	fe := newEnv()
	p, err := Parse([]byte(minimalDoc), fe.env())
	if err != nil {
		t.Fatal(err)
	}
	c := p.Config
	if c.Version != model.ConfigVersion || c.PromptSHA256 != sha(promptText) || c.SegmentBytes != 700 || c.SourceNamespace != "ns-1" ||
		c.OutputSchemaVer != extraction.OutputSchemaVersion || c.SegmentationSpec != segment.SpecSHA256() || c.WireFormat != model.WireFormatVersion ||
		c.VisibleParts != model.VisiblePartsVersion || c.MappingVersion != model.MappingVersion || c.ResolverVersion != model.ResolverVersion ||
		c.ApplyPolicy != model.ApplyPolicyVersion || c.TimePolicy != model.TimePolicyVersion || c.TimeBindingSHA256 != "" {
		t.Fatalf("config: %+v", c)
	}
	cs, err := runner.CompileSchema([]byte(schemaText))
	if err != nil {
		t.Fatal(err)
	}
	if c.SchemaSHA256 != sha(string(cs.Canonical())) {
		t.Fatal("schema_sha256 must be the sha of the canonical compiled schema (what the Executor preflight checks)")
	}
	if c.RunnerProfile != fakeProfile || c.RunnerProfileID != model.RunnerProfileDigest(fakeProfile) {
		t.Fatal("profile comes from the runner config")
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	tpl := p.Template
	if tpl.Instructions != promptText || string(tpl.Schema) != schemaText || tpl.Limits != (runner.Limits{MaxInputBytes: 4000, MaxOutputBytes: 8000, MaxOutputTokens: 1000}) {
		t.Fatalf("template: %+v", tpl)
	}
	if p.Budget.Mode != model.BudgetSubscription || p.Budget.MaxCallsPerWork != 2 || p.Budget.MaxUnknownAttempts != nil || p.RunnerConfig != "runner.json" || p.Freeze != nil {
		t.Fatalf("budget/rest: %+v", p)
	}
}

func TestIdentityIsConfigIDNotTheFileHash(t *testing.T) {
	a, err := Parse([]byte(minimalDoc), newEnv().env())
	if err != nil {
		t.Fatal(err)
	}
	// Path, whitespace, freeze, budget and limits are not identity.
	other := strings.Replace(minimalDoc, `"runner_config":"runner.json"`, `"runner_config":"/elsewhere/r.json"`, 1)
	other = strings.Replace(other, `"max_calls_per_work":2`, `"max_calls_per_work":3,"max_unknown_attempts":4`, 1)
	other = strings.Replace(other, `"max_output_tokens":1000`, `"max_output_tokens":900`, 1)
	other = strings.TrimSuffix(other, "}") + `,"freeze":{"data_sha256":"abc"}}`
	fe := newEnv()
	b, err := Parse([]byte("  "+other+"\n"), fe.env())
	if err != nil {
		t.Fatal(err)
	}
	if a.Config.ID() != b.Config.ID() {
		t.Fatal("ExtractionConfig.ID must not depend on file path, freeze, budget or limits")
	}
	if string(b.Freeze) != `{"data_sha256":"abc"}` || b.Budget.MaxCallsPerWork != 3 || *b.Budget.MaxUnknownAttempts != 4 {
		t.Fatalf("freeze/budget not echoed: %+v", b)
	}
	// A pinned field is identity.
	c, err := Parse([]byte(strings.Replace(minimalDoc, `"segment_bytes":700`, `"segment_bytes":701`, 1)), newEnv().env())
	if err != nil || c.Config.ID() == a.Config.ID() {
		t.Fatalf("segment_bytes must change the id (%v)", err)
	}
	fe2 := newEnv()
	fe2.files["prompt.txt"] += "!"
	d, err := Parse([]byte(minimalDoc), fe2.env())
	if err != nil || d.Config.ID() == a.Config.ID() {
		t.Fatal("prompt bytes must change the id")
	}
}

func TestTimeZoneAndBindingAreParsed(t *testing.T) {
	doc := strings.Replace(minimalDoc, `"segment_bytes":700`, `"segment_bytes":700,"time_zone":"Europe/Moscow","time_binding_sha256":"`+strings.Repeat("a", 64)+`"`, 1)
	p, err := Parse([]byte(doc), newEnv().env())
	if err != nil || p.TimeZone != "Europe/Moscow" || p.Config.TimeBindingSHA256 != strings.Repeat("a", 64) {
		t.Fatalf("%+v %v", p, err)
	}
	for name, bad := range map[string]string{
		"zone":    `"time_zone":"Mars/Base"`,
		"binding": `"time_binding_sha256":"xyz"`,
	} {
		if _, err := Parse([]byte(strings.Replace(minimalDoc, `"segment_bytes":700`, `"segment_bytes":700,`+bad, 1)), newEnv().env()); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUnsupportedLimitsAreUnsupportedMode(t *testing.T) {
	for name, extra := range map[string]string{"tokens": `,"max_total_tokens":5`, "cost": `,"max_cost":"1.0"`} {
		doc := strings.Replace(minimalDoc, `"max_output_tokens":1000`, `"max_output_tokens":1000`+extra, 1)
		_, err := Parse([]byte(doc), newEnv().env())
		if !errors.Is(err, model.ErrInvalid) || model.ReasonOf(err) != model.ReasonUnsupportedMode {
			t.Errorf("%s: %v (reason %q)", name, err, model.ReasonOf(err))
		}
	}
	// Explicit zero/empty is "not set".
	doc := strings.Replace(minimalDoc, `"max_output_tokens":1000`, `"max_output_tokens":1000,"max_total_tokens":0,"max_cost":""`, 1)
	if _, err := Parse([]byte(doc), newEnv().env()); err != nil {
		t.Fatalf("zero means unset: %v", err)
	}
}

func TestParseRefusals(t *testing.T) {
	rep := func(old, new string) string { return strings.Replace(minimalDoc, old, new, 1) }
	cases := map[string]string{
		"empty":                ``,
		"not object":           `[]`,
		"trailing":             minimalDoc + `{}`,
		"wrong version":        rep(`extract-config/1`, `extract-config/2`),
		"unknown field":        rep(`"segment_bytes":700`, `"segment_bytes":700,"bogus":1`),
		"duplicate key":        rep(`"segment_bytes":700`, `"segment_bytes":700,"segment_bytes":700`),
		"missing runner":       rep(`"runner_config":"runner.json",`, ``),
		"missing prompt":       rep(`"prompt_file":"prompt.txt",`, ``),
		"missing schema":       rep(`"schema_file":"schema.json",`, ``),
		"missing namespace":    rep(`,"source_namespace":"ns-1"`, ``),
		"zero segment":         rep(`"segment_bytes":700`, `"segment_bytes":0`),
		"float segment":        rep(`"segment_bytes":700`, `"segment_bytes":7.5`),
		"no limits":            rep(`"limits":{"max_input_bytes":4000,"max_output_bytes":8000,"max_output_tokens":1000},`, ``),
		"zero input limit":     rep(`"max_input_bytes":4000`, `"max_input_bytes":0`),
		"zero output tokens":   rep(`"max_output_tokens":1000`, `"max_output_tokens":0`),
		"no budget":            rep(`,"budget":{"mode":"subscription","max_calls_per_work":2}`, ``),
		"bad mode":             rep(`"subscription"`, `"free"`),
		"zero calls per work":  rep(`"max_calls_per_work":2`, `"max_calls_per_work":0`),
		"negative unknown cap": rep(`"max_calls_per_work":2`, `"max_calls_per_work":2,"max_unknown_attempts":0`),
		"stale segmentation":   rep(`"segment_bytes":700`, `"segment_bytes":700,"segmentation_spec":"`+strings.Repeat("0", 64)+`"`),
		"freeze not object":    rep(`"segment_bytes":700`, `"segment_bytes":700,"freeze":[1]`),
		"invalid utf8 prompt":  minimalDoc, // replaced below
	}
	delete(cases, "invalid utf8 prompt")
	for name, d := range cases {
		_, err := Parse([]byte(d), newEnv().env())
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	fe := newEnv()
	fe.files["prompt.txt"] = "bad \xff utf8"
	if _, err := Parse([]byte(minimalDoc), fe.env()); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("non-UTF-8 prompt: %v", err)
	}
	fe = newEnv()
	fe.files["schema.json"] = `{"type":"nonsense"}`
	if _, err := Parse([]byte(minimalDoc), fe.env()); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("uncompilable schema: %v", err)
	}
	fe = newEnv()
	delete(fe.files, "prompt.txt")
	if _, err := Parse([]byte(minimalDoc), fe.env()); err == nil {
		t.Error("missing prompt file accepted")
	}
	fe = newEnv()
	fe.perr = errors.New("runner config unreadable")
	if _, err := Parse([]byte(minimalDoc), fe.env()); err == nil {
		t.Error("profile failure accepted")
	}
}

func TestErrorsNeverEchoFileContents(t *testing.T) {
	fe := newEnv()
	fe.files["schema.json"] = `{"type":"SECRET-SCHEMA-VALUE"}`
	_, err := Parse([]byte(minimalDoc), fe.env())
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("%v", err)
	}
	fe = newEnv()
	fe.files["prompt.txt"] = "SECRET-PROMPT \xff"
	_, err = Parse([]byte(minimalDoc), fe.env())
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("%v", err)
	}
}

func TestParseReadsOnlyTheNamedFiles(t *testing.T) {
	fe := newEnv()
	if _, err := Parse([]byte(minimalDoc), fe.env()); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint([]string{"runner.json", "prompt.txt", "schema.json"})
	got := append([]string(nil), fe.reads...)
	// order is not part of the contract
	if len(got) != 3 || !strings.Contains(fmt.Sprint(got), "runner.json") || !strings.Contains(fmt.Sprint(got), "prompt.txt") || !strings.Contains(fmt.Sprint(got), "schema.json") {
		t.Fatalf("reads %v, want the set %s", got, want)
	}
}
