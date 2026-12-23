package armadapter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armtest"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/answer/armadapter"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

// recorder is a fake backend that returns one completion and keeps the requests it got.
type recorder struct {
	content string
	reqs    []runner.Request
}

func (r *recorder) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "m", MaxOutputTokens: answer.MaxOutputTokens, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "t/1"}
}

func (r *recorder) Generate(_ context.Context, req runner.Request) runner.Completion {
	r.reqs = append(r.reqs, req)
	one := int64(1)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(r.content),
		Usage: runner.Usage{ProviderRequests: &one, InputTokens: &one, OutputTokens: &one}}
}

// The synthetic packed context: what the G3 pack stage would hand to RenderInput.
const (
	packed   = `{"items":[{"id":"c1","kind":"source","text":"alpha"},{"id":"c2","kind":"source","text":"beta"}]}`
	question = "what is alpha?"
)

// A static arm run through the executor and armdb sends the same request and reaches the
// same verdict and selected output as the G3 answer path does for the same input.
func TestStaticArmEqualsG3Answer(t *testing.T) {
	for _, c := range []struct {
		name, pack, content string
		want                arm.TerminalOutcome
	}{
		{"valid", packed, `{"answer":"alpha","abstained":false,"citations":["c1"]}`, arm.OutcomeFinal},
		{"citation not packed", packed, `{"answer":"alpha","abstained":false,"citations":["c9"]}`, arm.OutcomeProtocolError},
		{"empty pack, abstention", "", `{"answer":"","abstained":true,"citations":[]}`, arm.OutcomeFinal},
		{"empty pack, citation of nothing", "", `{"answer":"alpha","abstained":false,"citations":["c1"]}`, arm.OutcomeProtocolError},
	} {
		t.Run(c.name, func(t *testing.T) {
			// G3 side: its request, its backend call, its C1 verdict.
			g3Payload, included := []byte(c.pack), []retrieve.ContextID{"c1", "c2"}
			if c.pack == "" { // G3 packs no candidates into its empty context
				pc, err := retrieve.Pack(retrieve.DefaultH1(), retrieve.Candidates{})
				if err != nil {
					t.Fatal(err)
				}
				g3Payload, included = pc.Payload, nil
			}
			input, err := answer.RenderInput(question, g3Payload)
			if err != nil {
				t.Fatal(err)
			}
			g3 := &recorder{content: c.content}
			res, err := runner.Run(context.Background(), g3, answer.RequestFor("g3-task", input))
			if err != nil {
				t.Fatal(err)
			}
			out, perr := answer.ParseOutput(res.Payload)
			if perr == nil {
				perr = answer.Validate(out, retrieve.PackedContext{Included: included})
			}
			if (perr == nil) != (c.want == arm.OutcomeFinal) {
				t.Fatalf("fixture: G3 verdict %v, want %s", perr, c.want)
			}

			// Arm side.
			be := &recorder{content: c.content}
			got, final := runArm(t, be, c.pack)
			if got.Code != c.want {
				t.Fatalf("outcome %s, want %s", got.Code, c.want)
			}
			if len(be.reqs) != 1 {
				t.Fatalf("%d backend calls", len(be.reqs))
			}
			a, b := be.reqs[0], g3.reqs[0]
			a.TaskID, a.AttemptID, b.TaskID, b.AttemptID = "", "", "", ""
			if !reflect.DeepEqual(a, b) {
				t.Errorf("requests differ:\narm %+v\nG3  %+v", a, b)
			}
			if c.want == arm.OutcomeFinal && string(final) != string(res.Payload) {
				t.Errorf("selected output %s, G3 %s", final, res.Payload)
			}
		})
	}
}

// runArm runs the static arm over a real run.db and the bridge (pack "" is a no_hit pack); it returns the outcome and
// the final answer bytes.
func runArm(t *testing.T, be *recorder, pack string) (arm.Outcome, []byte) {
	t.Helper()
	const scope, store = "arm-answer-static", "store-1"
	db, err := rundb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.EnsureRun(rundb.RunSpec{Scope: scope, Kind: "answer", PlanSHA: ident.HashBytes([]byte("plan")),
		StageCapPico: 1_000_000_000_000, CallsCap: 10, Billing: rundb.BillingMetered,
		MaxAttempts: 1, Retry: []string{"transport"}, Extra: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Lease(scope, "test", time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	price, err := pricetable.Parse([]byte(fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates",`+
		`"rates":{"input":1,"output":1,"cache_read":1,"cache_write":1},`+
		`"reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":1,"max_output_tokens":1}}}]}`, model.RunnerProfileDigest(be.Profile()))))
	if err != nil {
		t.Fatal(err)
	}
	spec := arm.ArmSpec{ID: "static-g3", Version: "1", Kind: arm.KindStatic, PolicyConfig: []byte("p"),
		Bootstrap: &arm.ToolSpec{Name: "pack", ArgsSchema: json.RawMessage(`{}`)},
		Limits: arm.Limits{MaxDecisions: 1, MaxToolResultBytes: 1 << 16, MaxDeliveredBytes: 1 << 16,
			MaxBootstrapBytes: 1 << 16, MaxModelInputBytes: 1 << 17}}
	task := arm.TaskKey{CaseID: "c1", Cell: "static-g3"}
	br, err := armdb.NewBridge(armdb.Config{DB: db, Scope: scope, Backend: be, Timeout: 5 * time.Second, ProfileID: "p",
		Price: price, Limits: armadapter.Limits, Now: time.Now,
		ReserveBound: func(string, int, int) (int64, error) { return 1000, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := br.Init(); err != nil {
		t.Fatal(err)
	}
	if err := br.Seal([]armdb.ParentSpec{{Task: task, QID: "q1"}}); err != nil {
		t.Fatal(err)
	}
	tools := &armtest.FakeTools{Store: store, Handler: func(arm.ToolCall) arm.ToolResult {
		target := arm.HandleTarget{Span: &model.SpanRef{EventID: "e1", Revision: 1, Start: 0, End: 5}}
		if pack == "" {
			return arm.ToolResult{Code: arm.ToolNoHit}
		}
		return arm.ToolResult{Code: arm.ToolOK, Items: []arm.ToolItem{{Target: target, Text: pack}}}
	}}
	a := &arm.StaticArm{ArmSpec: spec, Render: armadapter.Render, Parse: armadapter.Parse}
	ex := arm.NewExecutor(arm.ExecConfig{Journal: br.Journal(), Admission: br.Admission(), Model: br.Model(),
		Tools: tools, ProfileID: "p", SpecDigest: "digest"})
	out, err := ex.Run(context.Background(), a, task, arm.CaseInput{CaseID: "c1", StorePin: store, Question: question, QueryNow: "2026-01-01"})
	if err != nil {
		t.Fatal(err)
	}
	var final []byte
	if out.Final != nil {
		final = out.Final.Answer
	}
	return out, final
}
