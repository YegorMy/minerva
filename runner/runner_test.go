package runner_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
)

type fakeBackend struct {
	prof  runner.Profile
	calls int
	fn    func(ctx context.Context, req runner.Request) runner.Completion
}

func (f *fakeBackend) Profile() runner.Profile { return f.prof }
func (f *fakeBackend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	f.calls++
	return f.fn(ctx, req)
}

func prof() runner.Profile {
	return runner.Profile{Kind: "fake", BaseURL: "http://127.0.0.1:1/v1", Model: "m", ModelRevision: "r1", Temperature: fp64(0), MaxOutputTokens: 100, JSONSchemaMode: runner.SchemaModeNone, AdapterVersion: "v1"}
}

const objSchema = `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`

func baseReq() runner.Request {
	return runner.Request{TaskID: "t", AttemptID: "a1", Instructions: "do", Input: "in", Schema: []byte(objSchema), Labels: map[string]string{"arm": "x"}}
}

func okBackend(content string) *fakeBackend {
	return &fakeBackend{prof: prof(), fn: func(context.Context, runner.Request) runner.Completion {
		n := int64(3)
		return runner.Completion{Status: runner.StatusOK, Content: []byte(content), Usage: runner.Usage{InputTokens: &n}, ActualModel: "m-actual"}
	}}
}

func TestRunOK(t *testing.T) {
	b := okBackend(` {"n": 5} `)
	res, err := runner.Run(context.Background(), b, baseReq())
	if err != nil || res.Status != runner.StatusOK {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if string(res.Payload) != `{"n":5}` || res.Usage.AdapterAttempts != 1 || *res.Usage.InputTokens != 3 || res.Usage.OutputTokens != nil {
		t.Fatalf("%+v", res)
	}
	if res.Backend.ActualModel != "m-actual" || res.Backend.RequestedModel != "m" || res.Backend.ServerVersion != "" || res.Fingerprint == "" {
		t.Fatalf("%+v", res.Backend)
	}
}

func TestRequestRejectedBeforeCall(t *testing.T) {
	mut := func(f func(*runner.Request)) runner.Request { r := baseReq(); f(&r); return r }
	tests := []struct {
		name string
		req  runner.Request
		want error
		code runner.ErrorCode
	}{
		{"missing attempt", mut(func(r *runner.Request) { r.AttemptID = "" }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"missing task", mut(func(r *runner.Request) { r.TaskID = "" }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"missing schema", mut(func(r *runner.Request) { r.Schema = nil }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"schema not json", mut(func(r *runner.Request) { r.Schema = []byte(`{`) }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"schema ref", mut(func(r *runner.Request) { r.Schema = []byte(`{"$ref":"#/x"}`) }), runner.ErrUnsupported, runner.CodeUnsupported},
		{"schema anyOf nested", mut(func(r *runner.Request) { r.Schema = []byte(`{"type":"object","properties":{"a":{"anyOf":[]}}}`) }), runner.ErrUnsupported, runner.CodeUnsupported},
		{"schema pattern", mut(func(r *runner.Request) { r.Schema = []byte(`{"type":"string","pattern":"a"}`) }), runner.ErrUnsupported, runner.CodeUnsupported},
		{"schema const", mut(func(r *runner.Request) { r.Schema = []byte(`{"const":1}`) }), runner.ErrUnsupported, runner.CodeUnsupported},
		{"schema addl object", mut(func(r *runner.Request) { r.Schema = []byte(`{"additionalProperties":{"type":"string"}}`) }), runner.ErrUnsupported, runner.CodeUnsupported},
		{"schema too deep", mut(func(r *runner.Request) {
			r.Schema = []byte(strings.Repeat(`{"items":`, 40) + `{}` + strings.Repeat(`}`, 40))
		}), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"oversize input", mut(func(r *runner.Request) { r.Limits.MaxInputBytes = 4; r.Input = "12345" }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"empty input", mut(func(r *runner.Request) { r.Input = "" }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"bad utf8", mut(func(r *runner.Request) { r.Input = "\xff" }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"token cap", mut(func(r *runner.Request) { r.Limits.MaxTotalTokens = 10 }), runner.ErrUnsupported, runner.CodeUnsupported},
		{"cost cap", mut(func(r *runner.Request) { r.Limits.MaxCost = "1.00" }), runner.ErrUnsupported, runner.CodeUnsupported},
		{"negative limit", mut(func(r *runner.Request) { r.Limits.MaxOutputBytes = -1 }), runner.ErrInvalid, runner.CodeInvalidRequest},
		{"too many labels", mut(func(r *runner.Request) {
			r.Labels = map[string]string{}
			for i := 0; i < 40; i++ {
				r.Labels[strings.Repeat("k", i+1)] = "v"
			}
		}), runner.ErrInvalid, runner.CodeInvalidRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := okBackend(`{"n":1}`)
			res, err := runner.Run(context.Background(), b, tc.req)
			if !errors.Is(err, tc.want) || b.calls != 0 || res.Status != runner.StatusFailed || res.ErrorCode != tc.code || res.Usage.AdapterAttempts != 0 {
				t.Fatalf("err=%v calls=%d res=%+v", err, b.calls, res)
			}
		})
	}
}

func TestFingerprint(t *testing.T) {
	base := baseReq()
	fp := func(r runner.Request, p runner.Profile) string {
		t.Helper()
		s, err := runner.Fingerprint(r, p)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ref := fp(base, prof())
	if len(ref) != 64 || ref != fp(base, prof()) {
		t.Fatal("unstable")
	}
	same := base
	same.AttemptID = "other"
	same.TaskID = "other-task"
	if fp(same, prof()) != ref {
		t.Fatal("AttemptID/TaskID must not change the fingerprint")
	}
	same = base
	same.Limits = runner.Limits{MaxInputBytes: runner.DefaultMaxInputBytes, MaxOutputBytes: runner.DefaultMaxOutputBytes}
	if fp(same, prof()) != ref {
		t.Fatal("explicit defaults must equal implicit")
	}
	same = base
	same.Schema = []byte(` { "additionalProperties":false, "required":["n"], "properties":{"n":{"type":"integer"}}, "type":"object" } `)
	if fp(same, prof()) != ref {
		t.Fatal("schema key order/whitespace must not matter")
	}
	reqs := map[string]func(*runner.Request){
		"instructions": func(r *runner.Request) { r.Instructions = "x" },
		"input":        func(r *runner.Request) { r.Input = "x" },
		"schema":       func(r *runner.Request) { r.Schema = []byte(`{"type":"object"}`) },
		"label value":  func(r *runner.Request) { r.Labels = map[string]string{"arm": "y"} },
		"label key":    func(r *runner.Request) { r.Labels = map[string]string{"arm2": "x"} },
		"no labels":    func(r *runner.Request) { r.Labels = nil },
		"max in":       func(r *runner.Request) { r.Limits.MaxInputBytes = 99 },
		"max out":      func(r *runner.Request) { r.Limits.MaxOutputBytes = 99 },
		"max tokens":   func(r *runner.Request) { r.Limits.MaxOutputTokens = 99 },
	}
	seen := map[string]string{ref: "base"}
	check := func(name, got string) {
		if prev, dup := seen[got]; dup {
			t.Fatalf("%s collides with %s", name, prev)
		}
		seen[got] = name
	}
	for name, f := range reqs {
		r := base
		f(&r)
		check(name, fp(r, prof()))
	}
	profs := map[string]func(*runner.Profile){
		"kind":     func(p *runner.Profile) { p.Kind = "k2" },
		"base_url": func(p *runner.Profile) { p.BaseURL = "http://127.0.0.1:2/v1" },
		"model":    func(p *runner.Profile) { p.Model = "m2" },
		"revision": func(p *runner.Profile) { p.ModelRevision = "r2" },
		"temp":     func(p *runner.Profile) { p.Temperature = fp64(0.5) },
		"temp nil": func(p *runner.Profile) { p.Temperature = nil },
		"tlp":      func(p *runner.Profile) { p.TokenLimitParam = "max_completion_tokens" },
		"effort":   func(p *runner.Profile) { p.ReasoningEffort = "low" },
		"maxtok":   func(p *runner.Profile) { p.MaxOutputTokens = 101 },
		"mode":     func(p *runner.Profile) { p.JSONSchemaMode = runner.SchemaModeNative },
		"adapter":  func(p *runner.Profile) { p.AdapterVersion = "v2" },
	}
	for name, f := range profs {
		p := prof()
		f(&p)
		check("profile "+name, fp(base, p))
	}
}

func TestPostProcessing(t *testing.T) {
	tests := []struct {
		name    string
		schema  string
		content string
		code    runner.ErrorCode
	}{
		{"malformed", objSchema, `{"n":`, runner.CodeMalformedJSON},
		{"fenced", objSchema, "```json\n{\"n\":1}\n```", runner.CodeMalformedJSON},
		{"trailing", objSchema, `{"n":1} {"n":2}`, runner.CodeMalformedJSON},
		{"trailing garbage", objSchema, `{"n":1} x`, runner.CodeMalformedJSON},
		{"empty", objSchema, `  `, runner.CodeMalformedJSON},
		{"too deep", `{}`, strings.Repeat(`[`, 100) + strings.Repeat(`]`, 100), runner.CodeMalformedJSON},
		{"wrong type", objSchema, `{"n":"1"}`, runner.CodeSchemaViolation},
		{"not object", objSchema, `[1]`, runner.CodeSchemaViolation},
		{"missing required", objSchema, `{}`, runner.CodeSchemaViolation},
		{"additional", objSchema, `{"n":1,"x":2}`, runner.CodeSchemaViolation},
		{"integer vs number", objSchema, `{"n":1.5}`, runner.CodeSchemaViolation},
		{"enum", `{"enum":["a","b",1,null]}`, `"c"`, runner.CodeSchemaViolation},
		{"minLength", `{"type":"string","minLength":2}`, `"a"`, runner.CodeSchemaViolation},
		{"maxLength runes", `{"type":"string","maxLength":2}`, `"ééé"`, runner.CodeSchemaViolation},
		{"minItems", `{"type":"array","minItems":2}`, `[1]`, runner.CodeSchemaViolation},
		{"maxItems", `{"type":"array","maxItems":1}`, `[1,2]`, runner.CodeSchemaViolation},
		{"items", `{"type":"array","items":{"type":"string"}}`, `["a",1]`, runner.CodeSchemaViolation},
		{"oversize", `{}`, `"` + strings.Repeat("a", 400) + `"`, runner.CodeOutputTooLarge},
		{"ok integer as 2.0", `{"type":"integer"}`, `2.0`, ""},
		{"ok number", `{"type":"number"}`, `1.5e3`, ""},
		{"ok type array", `{"type":["string","null"]}`, `null`, ""},
		{"ok enum number", `{"enum":[1]}`, `1.0`, ""},
		{"ok runes", `{"type":"string","maxLength":3}`, `"ééé"`, ""},
		{"ok unconstrained extra", `{"type":"object","properties":{"a":{"type":"string"}}}`, `{"a":"x","b":[1]}`, ""},
		{"ignored keywords", `{"title":"t","description":"d","$schema":"https://json-schema.org/draft/2020-12/schema","$comment":"c","type":"boolean"}`, `true`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := okBackend(tc.content)
			req := baseReq()
			req.Schema = []byte(tc.schema)
			req.Limits.MaxOutputBytes = 300
			res, err := runner.Run(context.Background(), b, req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.code == "" {
				if res.Status != runner.StatusOK || len(res.Payload) == 0 {
					t.Fatalf("%+v", res)
				}
				return
			}
			if res.Status != runner.StatusFailed || res.ErrorCode != tc.code || res.Payload != nil {
				t.Fatalf("%+v", res)
			}
			// usage from the provider response is still reported
			if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 3 {
				t.Fatalf("usage lost: %+v", res.Usage)
			}
		})
	}
}

func TestBackendOutcomes(t *testing.T) {
	canary := "CANARY-7f3a"
	tests := []struct {
		name   string
		fn     func(context.Context, runner.Request) runner.Completion
		status runner.Status
		code   runner.ErrorCode
	}{
		{"failed passthrough", func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeRefusal}
		}, runner.StatusFailed, runner.CodeRefusal},
		{"failed without code", func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusFailed}
		}, runner.StatusUnknown, runner.CodeUnknownOutcome},
		{"ok with code", func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusOK, ErrorCode: runner.CodeRefusal, Content: []byte(`{"n":1}`)}
		}, runner.StatusUnknown, runner.CodeUnknownOutcome},
		{"unknown", func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
		}, runner.StatusUnknown, runner.CodeUnknownOutcome},
		{"cancelled with live ctx", func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled}
		}, runner.StatusUnknown, runner.CodeUnknownOutcome},
		{"canary never leaks from schema violation", func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1,"` + canary + `":1}`)}
		}, runner.StatusFailed, runner.CodeSchemaViolation},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBackend{prof: prof(), fn: tc.fn}
			req := baseReq()
			req.Input = canary
			req.Instructions = canary
			res, err := runner.Run(context.Background(), b, req)
			if err != nil || res.Status != tc.status || res.ErrorCode != tc.code {
				t.Fatalf("err=%v res=%+v", err, res)
			}
			if strings.Contains(res.Diagnostics.Detail, canary) {
				t.Fatalf("diagnostics leak: %q", res.Diagnostics.Detail)
			}
		})
	}
}

func TestCancellation(t *testing.T) {
	t.Run("before call", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		b := okBackend(`{"n":1}`)
		res, err := runner.Run(ctx, b, baseReq())
		if err != nil || b.calls != 0 || res.Status != runner.StatusCancelled || res.ErrorCode != runner.CodeCancelled || res.Usage.AdapterAttempts != 0 {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("late payload discarded, reported accounting kept", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		amt := "0.01"
		b := &fakeBackend{prof: prof(), fn: func(context.Context, runner.Request) runner.Completion {
			cancel()
			return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1}`), Usage: runner.Usage{
				ProviderRequests: p64(1), InputTokens: p64(9), Cost: runner.Cost{Amount: &amt, Currency: "USD", Source: runner.CostReported}}}
		}}
		res, _ := runner.Run(ctx, b, baseReq())
		if res.Status != runner.StatusCancelled || res.Payload != nil || res.Usage.AdapterAttempts != 1 ||
			res.Usage.InputTokens == nil || *res.Usage.InputTokens != 9 || *res.Usage.ProviderRequests != 1 || res.Usage.Cost.Amount == nil || *res.Usage.Cost.Amount != "0.01" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("cancelled without reported usage stays unknown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		b := &fakeBackend{prof: prof(), fn: func(context.Context, runner.Request) runner.Completion {
			cancel()
			return runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled}
		}}
		res, _ := runner.Run(ctx, b, baseReq())
		if res.Status != runner.StatusCancelled || res.Usage.InputTokens != nil || res.Usage.Cost.Amount != nil {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("default deadline applied", func(t *testing.T) {
		var has bool
		b := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
			d, ok := ctx.Deadline()
			has = ok && time.Until(d) > 100*time.Second && time.Until(d) <= runner.DefaultTimeout
			return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1}`)}
		}}
		runner.Run(context.Background(), b, baseReq())
		if !has {
			t.Fatal("no default deadline")
		}
	})
}

func TestInconsistentBackendKeepsAccounting(t *testing.T) {
	b := &fakeBackend{prof: prof(), fn: func(context.Context, runner.Request) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, ErrorCode: runner.CodeRefusal, Content: []byte(`{"n":1}`), Usage: runner.Usage{InputTokens: p64(4)}}
	}}
	res, _ := runner.Run(context.Background(), b, baseReq())
	if res.Status != runner.StatusUnknown || res.Payload != nil || res.Usage.InputTokens == nil || *res.Usage.InputTokens != 4 {
		t.Fatalf("%+v", res)
	}
}

func TestUsageSanitized(t *testing.T) {
	neg := int64(-1)
	amt := "bad"
	b := &fakeBackend{prof: prof(), fn: func(context.Context, runner.Request) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1}`), Usage: runner.Usage{InputTokens: &neg, Cost: runner.Cost{Amount: &amt, Currency: "USD", Source: runner.CostReported}}}
	}}
	res, _ := runner.Run(context.Background(), b, baseReq())
	if res.Usage.InputTokens != nil || res.Usage.Cost.Amount != nil || res.Usage.Cost.Source != runner.CostUnknown {
		t.Fatalf("%+v", res.Usage)
	}
}

func p64(n int64) *int64 { return &n }

func TestAggregate(t *testing.T) {
	var a runner.Aggregate
	amt1, amt2 := "0.5", "1.25"
	us := []runner.Usage{
		{AdapterAttempts: 1, ProviderRequests: p64(1), InputTokens: p64(10), OutputTokens: p64(2), Cost: runner.Cost{Amount: &amt1, Currency: "USD", Source: runner.CostReported}},
		{AdapterAttempts: 1, InputTokens: nil, OutputTokens: p64(0), Cost: runner.Cost{Source: runner.CostUnknown}},
		{AdapterAttempts: 1, ProviderRequests: p64(1), InputTokens: p64(5), Cost: runner.Cost{Amount: &amt2, Currency: "USD", Source: runner.CostReported}},
	}
	for _, u := range us {
		if err := a.Add(u); err != nil {
			t.Fatal(err)
		}
	}
	if a.Attempts != 3 || a.InputTokens != (runner.Subtotal{Known: 15, UnknownAttempts: 1}) || a.OutputTokens != (runner.Subtotal{Known: 2, UnknownAttempts: 1}) ||
		a.ProviderRequests != (runner.Subtotal{Known: 2, UnknownAttempts: 1}) || a.CacheReadTokens.UnknownAttempts != 3 || a.UnknownCostAttempts != 1 {
		t.Fatalf("%+v", a)
	}
	if got := a.CostTotals()["USD"]; got != "1.75" {
		t.Fatalf("cost %q", got)
	}
}

func TestAggregateErrors(t *testing.T) {
	bad := "x1"
	cost := "1"
	neg := int64(-1)
	cases := map[string]runner.Usage{
		"negative attempts":           {AdapterAttempts: -1},
		"two attempts":                {AdapterAttempts: 2},
		"negative tokens":             {AdapterAttempts: 1, InputTokens: &neg},
		"bad amount":                  {AdapterAttempts: 1, Cost: runner.Cost{Amount: &bad, Currency: "USD", Source: runner.CostReported}},
		"zero attempts with tokens":   {AdapterAttempts: 0, InputTokens: p64(1)},
		"zero attempts with requests": {AdapterAttempts: 0, ProviderRequests: p64(1)},
		"zero attempts with cost":     {AdapterAttempts: 0, Cost: runner.Cost{Amount: &cost, Currency: "USD", Source: runner.CostReported}},
		"overflow":                    {AdapterAttempts: 1, InputTokens: p64(1)},
	}
	for name, u := range cases {
		t.Run(name, func(t *testing.T) {
			var a runner.Aggregate
			if name == "overflow" {
				if err := a.Add(runner.Usage{AdapterAttempts: 1, InputTokens: p64(math.MaxInt64)}); err != nil {
					t.Fatal(err)
				}
			}
			before := a
			if err := a.Add(u); !errors.Is(err, runner.ErrUsage) {
				t.Fatalf("err=%v", err)
			}
			if a.Attempts != before.Attempts || a.InputTokens != before.InputTokens || a.UnknownCostAttempts != before.UnknownCostAttempts {
				t.Fatalf("aggregate changed on error: %+v vs %+v", a, before)
			}
		})
	}
}

func TestAggregateZeroAttemptIdentity(t *testing.T) {
	var a runner.Aggregate
	// rejected before Generate
	b := okBackend(`{"n":1}`)
	r := baseReq()
	r.Limits.MaxTotalTokens = 5
	rej, err := runner.Run(context.Background(), b, r)
	if err == nil || rej.Usage.AdapterAttempts != 0 || rej.Usage.ProviderRequests == nil || *rej.Usage.ProviderRequests != 0 {
		t.Fatalf("%v %+v", err, rej.Usage)
	}
	// cancelled before Generate
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pre, _ := runner.Run(ctx, b, baseReq())
	for _, u := range []runner.Usage{rej.Usage, pre.Usage} {
		if err := a.Add(u); err != nil {
			t.Fatal(err)
		}
	}
	if a.Attempts != 0 || a.ProviderRequests != (runner.Subtotal{}) || a.InputTokens != (runner.Subtotal{}) || a.OutputTokens != (runner.Subtotal{}) || a.CacheReadTokens != (runner.Subtotal{}) || a.ReasoningTokens != (runner.Subtotal{}) || a.UnknownCostAttempts != 0 {
		t.Fatalf("zero-attempt results must be a no-op: %+v", a)
	}
	// real attempts: one known, one unknown
	known, _ := runner.Run(context.Background(), okBackend(`{"n":1}`), baseReq())
	unk, _ := runner.Run(context.Background(), &fakeBackend{prof: prof(), fn: func(context.Context, runner.Request) runner.Completion {
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
	}}, baseReq())
	for _, u := range []runner.Usage{known.Usage, unk.Usage} {
		if err := a.Add(u); err != nil {
			t.Fatal(err)
		}
	}
	if a.Attempts != 2 || a.InputTokens != (runner.Subtotal{Known: 3, UnknownAttempts: 1}) || a.UnknownCostAttempts != 2 {
		t.Fatalf("%+v", a)
	}
}

func TestStrictJSON(t *testing.T) {
	ok := []string{
		`{}`, ` {"a":1} `, "\t\r\n[1,2.5e3,-0,\"x\"]\n", `{"a":{"b":1},"c":{"b":2}}`, `{"a\u0062":1,"b2":2}`,
		`"\ud83d\ude00"`, "\"\uFFFD\"", "\"\xef\xbf\xbd\"", `null`, `true`, `{"\u00e9":1,"x":1}`,
	}
	for _, in := range ok {
		if err := runner.ValidateStrictJSON([]byte(in), 8); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
	bad := []string{
		``, ` `, `{`, `{"a":1,"a":2}`, `{"a":1,"\u0061":2}`, `{"x":{"a":1,"a":2}}`, `[{"a":1,"a":1}]`,
		"\"\xff\"", "\"\xc3\"", `"\ud800"`, `"\udc00"`, `"\ud800x"`, `"\ud800\u0041"`, `"\ud800\ud800"`,
		"\u00a0{}", "{}\u00a0", "\u00a0", "{} {}", `{"a":1}x`, `01`, `1.`, `[1,]`, `{"a":1,}`, "\"a\nb\"", `"\q"`, `"\u12G4"`,
		`[[[[[[[[[1]]]]]]]]]`,
	}
	for _, in := range bad {
		if err := runner.ValidateStrictJSON([]byte(in), 8); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestStrictIngress(t *testing.T) {
	cases := map[string]string{
		"duplicate":    `{"n":1,"n":2}`,
		"invalid utf8": "{\"n\":1,\"s\":\"\xff\"}",
		"lone surr":    `{"n":1,"s":"\ud800"}`,
		"nbsp":         "\u00a0{\"n\":1}",
	}
	for name, content := range cases {
		res, _ := runner.Run(context.Background(), okBackend(content), baseReq())
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedJSON || res.Payload != nil {
			t.Errorf("%s: %+v", name, res)
		}
		if strings.Contains(res.Diagnostics.Detail, `"n"`) {
			t.Errorf("%s: member name in detail", name)
		}
	}
	// accepted: pair, escaped key, same name in different objects, literal U+FFFD
	sch := []byte(`{"type":"object"}`)
	req := baseReq()
	req.Schema = sch
	for _, content := range []string{`{"s":"\ud83d\ude00","\u006e":1}`, `{"a":{"x":1},"b":{"x":2}}`, "{\"s\":\"\uFFFD\"}"} {
		res, _ := runner.Run(context.Background(), okBackend(content), req)
		if res.Status != runner.StatusOK {
			t.Errorf("%q: %+v", content, res)
		}
	}
	// schema itself is strict
	for _, sc := range []string{`{"type":"object","type":"string"}`, `{"properties":{"a":{},"a":{}}}`, "{\"title\":\"\xff\"}", `{"title":"\ud800"}`, "\u00a0{}"} {
		r := baseReq()
		r.Schema = []byte(sc)
		if _, err := runner.Run(context.Background(), okBackend(`{}`), r); !errors.Is(err, runner.ErrInvalid) {
			t.Errorf("schema %q: %v", sc, err)
		}
	}
}

func TestOutputBytesCap(t *testing.T) {
	run := func(content string, cap int) runner.Result {
		r := baseReq()
		r.Schema = []byte(`{}`)
		r.Limits.MaxOutputBytes = cap
		res, err := runner.Run(context.Background(), okBackend(content), r)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// cap / cap+1
	if res := run(`"abc"`, 5); res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
	if res := run(`"abcd"`, 5); res.ErrorCode != runner.CodeOutputTooLarge {
		t.Fatalf("%+v", res)
	}
	// ASCII whitespace counts toward the raw cap
	if res := run(strings.Repeat(" ", 400)+`{}`, 300); res.ErrorCode != runner.CodeOutputTooLarge || res.Payload != nil || res.Usage.InputTokens == nil {
		t.Fatalf("%+v", res)
	}
	if res := run(strings.Repeat(" ", 3)+`{}`, 5); res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
	// canonical expansion: literal U+2028 (3 bytes) becomes \u2028 (6 bytes)
	if res := run("\"\u2028\"", 5); res.ErrorCode != runner.CodeOutputTooLarge || res.Payload != nil || res.Usage.InputTokens == nil {
		t.Fatalf("raw 5 bytes, normalised 8 must exceed: %+v", res)
	}
	if res := run("\"\u2028\"", 8); res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
}

func TestSchemaPromptMode(t *testing.T) {
	var got runner.Request
	pp := prof()
	pp.JSONSchemaMode, pp.SchemaFraming = runner.SchemaModePrompt, runner.SchemaFramingVersion
	b := &fakeBackend{prof: pp, fn: func(_ context.Context, r runner.Request) runner.Completion {
		got = r
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1}`)}
	}}
	req := baseReq()
	req.Schema = []byte(` { "type":"object", "required":["n"], "properties":{"n":{"type":"integer"}} } `)
	res, err := runner.Run(context.Background(), b, req)
	if err != nil || res.Status != runner.StatusOK {
		t.Fatalf("%v %+v", err, res)
	}
	want := "do\n\nReturn exactly one JSON value that conforms to this JSON Schema:\n" + `{"properties":{"n":{"type":"integer"}},"required":["n"],"type":"object"}`
	if got.Instructions != want {
		t.Fatalf("got %q\nwant %q", got.Instructions, want)
	}
	// none/native leave instructions untouched
	for _, m := range []string{runner.SchemaModeNone, runner.SchemaModeNative} {
		p := prof()
		p.JSONSchemaMode = m
		b := &fakeBackend{prof: p, fn: func(_ context.Context, r runner.Request) runner.Completion {
			got = r
			return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1}`)}
		}}
		runner.Run(context.Background(), b, baseReq())
		if got.Instructions != "do" {
			t.Fatalf("%s: %q", m, got.Instructions)
		}
	}
	// fingerprint differs per mode
	fps := map[string]bool{}
	for _, m := range []string{runner.SchemaModeNone, runner.SchemaModePrompt, runner.SchemaModeNative} {
		p := prof()
		p.JSONSchemaMode = m
		if m == runner.SchemaModePrompt {
			p.SchemaFraming = runner.SchemaFramingVersion
		}
		fp, err := runner.Fingerprint(baseReq(), p)
		if err != nil || fps[fp] {
			t.Fatalf("%s: %v dup=%v", m, err, fps[fp])
		}
		fps[fp] = true
	}
	// prompt mode without the framing version, or an unknown mode, is refused before any call
	for _, p := range []runner.Profile{func() runner.Profile { p := prof(); p.JSONSchemaMode = runner.SchemaModePrompt; return p }(), func() runner.Profile { p := prof(); p.JSONSchemaMode = "x"; return p }()} {
		b := &fakeBackend{prof: p, fn: func(context.Context, runner.Request) runner.Completion { return runner.Completion{} }}
		if _, err := runner.Run(context.Background(), b, baseReq()); !errors.Is(err, runner.ErrInvalid) || b.calls != 0 {
			t.Fatalf("%v calls=%d", err, b.calls)
		}
	}
}

func TestFingerprintMatchesRun(t *testing.T) {
	for _, mode := range []string{"", runner.SchemaModeNone, runner.SchemaModePrompt, runner.SchemaModeNative} {
		p := prof()
		p.JSONSchemaMode = mode
		if mode == runner.SchemaModePrompt {
			p.SchemaFraming = runner.SchemaFramingVersion
		}
		fp, err := runner.Fingerprint(baseReq(), p)
		b := &fakeBackend{prof: p, fn: func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"n":1}`)}
		}}
		res, rerr := runner.Run(context.Background(), b, baseReq())
		if err != nil || rerr != nil || fp != res.Fingerprint || fp == "" {
			t.Fatalf("%q: %v %v %q vs %q", mode, err, rerr, fp, res.Fingerprint)
		}
	}
	pe, pn := prof(), prof()
	pe.JSONSchemaMode, pn.JSONSchemaMode = "", runner.SchemaModeNone
	a, _ := runner.Fingerprint(baseReq(), pe)
	b, _ := runner.Fingerprint(baseReq(), pn)
	if a != b {
		t.Fatal("empty and none must hash identically")
	}
	// Fingerprint rejects what Run rejects.
	bad := prof()
	bad.JSONSchemaMode = "x"
	if _, err := runner.Fingerprint(baseReq(), bad); !errors.Is(err, runner.ErrInvalid) {
		t.Fatal(err)
	}
	bad = prof()
	bad.SchemaFraming = runner.SchemaFramingVersion // framing without prompt mode
	if _, err := runner.Fingerprint(baseReq(), bad); !errors.Is(err, runner.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestEffectiveInstructionsBound(t *testing.T) {
	pp := prof()
	pp.JSONSchemaMode, pp.SchemaFraming = runner.SchemaModePrompt, runner.SchemaFramingVersion
	// A schema whose canonical form needs escaping/expansion: the title is ignored by
	// validation but kept in the canonical bytes; "<" and U+2028 are encoded verbatim by the
	// canonical encoder (no HTML escaping), so measure rather than assume.
	schema := []byte(`{"type":"object","title":"< >"}`)
	probe := baseReq()
	probe.Schema = schema
	probe.Instructions = ""
	var emptyLen int
	b := &fakeBackend{prof: pp, fn: func(_ context.Context, r runner.Request) runner.Completion {
		emptyLen = len(r.Instructions)
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{}`)}
	}}
	if _, err := runner.Run(context.Background(), b, probe); err != nil {
		t.Fatal(err)
	}
	room := runner.MaxInstructionsBytes - emptyLen
	if room <= 0 {
		t.Fatal("no room")
	}
	run := func(n int) (runner.Result, error, int) {
		r := baseReq()
		r.Schema = schema
		r.Instructions = strings.Repeat("a", n)
		b := &fakeBackend{prof: pp, fn: func(context.Context, runner.Request) runner.Completion {
			return runner.Completion{Status: runner.StatusOK, Content: []byte(`{}`)}
		}}
		res, err := runner.Run(context.Background(), b, r)
		return res, err, b.calls
	}
	if res, err, calls := run(room); err != nil || res.Status != runner.StatusOK || calls != 1 {
		t.Fatalf("cap: %v %+v", err, res)
	}
	res, err, calls := run(room + 1)
	if !errors.Is(err, runner.ErrInvalid) || calls != 0 || res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeInvalidRequest ||
		res.Usage.AdapterAttempts != 0 || res.Usage.ProviderRequests == nil || *res.Usage.ProviderRequests != 0 {
		t.Fatalf("cap+1: %v calls=%d %+v", err, calls, res)
	}
	r := baseReq()
	r.Schema = schema
	r.Instructions = strings.Repeat("a", room+1)
	if _, err := runner.Fingerprint(r, pp); !errors.Is(err, runner.ErrInvalid) {
		t.Fatalf("Fingerprint must reject too: %v", err)
	}
}

func fp64(f float64) *float64 { return &f }

// The fingerprint of an unchanged oMLX-style profile (temperature set, new dialect fields
// empty) was computed on the pre-dialect commit 82f0941 and must never change.
func TestGoldenFingerprintUnchangedProfile(t *testing.T) {
	p := runner.Profile{Kind: "openai-compatible", BaseURL: "http://127.0.0.1:3999/v1", Model: "omlx-model", ModelRevision: "rev-1", Temperature: fp64(0.2), MaxOutputTokens: 2048, JSONSchemaMode: runner.SchemaModePrompt, SchemaFraming: runner.SchemaFramingVersion, AdapterVersion: "openaicompat/1"}
	req := runner.Request{TaskID: "t", AttemptID: "a", Instructions: "Be brief.", Input: "hello", Schema: []byte(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`), Labels: map[string]string{"k": "v"}}
	got, err := runner.Fingerprint(req, p)
	const want = "14402d5e50cfa48a1f4fc9fb1f2648526c515888cc340af5d28ed7714e9c3b41"
	if err != nil || got != want {
		t.Fatalf("fingerprint drifted: %v %s", err, got)
	}
}

func TestDeadlineAfterDispatchIsUnknown(t *testing.T) {
	unknown := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
		<-ctx.Done()
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{InputTokens: p64(3)}}
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	res, _ := runner.Run(ctx, unknown, baseReq())
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeUnknownOutcome || res.Diagnostics.Detail != "deadline exceeded after dispatch" || res.Payload != nil {
		t.Fatalf("%+v", res)
	}
	// a backend that reports cancellation (not dispatched) stays cancelled on a deadline
	cancelled := &fakeBackend{prof: prof(), fn: func(ctx context.Context, _ runner.Request) runner.Completion {
		<-ctx.Done()
		return runner.Completion{Status: runner.StatusCancelled, ErrorCode: runner.CodeCancelled, Usage: runner.Usage{ProviderRequests: p64(0)}}
	}}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if res, _ := runner.Run(ctx2, cancelled, baseReq()); res.Status != runner.StatusCancelled {
		t.Fatalf("%+v", res)
	}
	// explicit cancel with an unknown completion stays cancelled
	ctx3, cancel3 := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel3() }()
	if res, _ := runner.Run(ctx3, unknown, baseReq()); res.Status != runner.StatusCancelled {
		t.Fatalf("%+v", res)
	}
}
