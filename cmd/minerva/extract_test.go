package main

// P2.4a CLI vectors C01 (help, invalid flags/config, exit codes, one JSON on stdout) and the
// resume/status input rules. The Driver/ApplyWindow-backed bodies arrive in part 2: every test
// here injects fake Run/Status dependencies and asserts only the CLI contract around them.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/morpheus"
	"aluna/minerva/report"
	"aluna/minerva/runner"
)

var cliProfile = runner.Profile{Kind: "fake", Model: "cli-m", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}

type cliGen struct{ calls *int }

func (g cliGen) Profile() runner.Profile { return cliProfile }
func (g cliGen) Run(context.Context, runner.Request) (runner.Result, error) {
	*g.calls++ // must never happen in these tests
	return runner.Result{}, errors.New("the fake generator must not run")
}

type rig struct {
	t                                         *testing.T
	dir, data                                 string
	subCfg, metCfg, scope, price, report      string
	genCalls, genBuilt, runCalls, statusCalls int
	gotRun                                    []extractRequest
	runFn                                     func(ctx context.Context, req extractRequest, p io.Writer) (report.Report, error)
	deps                                      extractDeps
}

func writeFile(t *testing.T, p, content string) string {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, dir: t.TempDir()}
	r.data = filepath.Join(r.dir, "must-not-exist")
	writeFile(t, filepath.Join(r.dir, "prompt.txt"), "Extract beliefs.")
	writeFile(t, filepath.Join(r.dir, "schema.json"), `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`)
	writeFile(t, filepath.Join(r.dir, "runner.json"), `{"placeholder":true}`)
	cfg := func(mode string) string {
		return `{"version":"extract-config/1","runner_config":"runner.json","prompt_file":"prompt.txt","schema_file":"schema.json","segment_bytes":700,"source_namespace":"ns-cli",` +
			`"limits":{"max_input_bytes":4000,"max_output_bytes":8000,"max_output_tokens":1000},"budget":{"mode":"` + mode + `","max_calls_per_work":2}}`
	}
	r.subCfg = writeFile(t, filepath.Join(r.dir, "sub.json"), cfg("subscription"))
	r.metCfg = writeFile(t, filepath.Join(r.dir, "met.json"), cfg("metered"))
	r.scope = writeFile(t, filepath.Join(r.dir, "scope.txt"), "conv-a\nconv-b\n\nconv-c\n")
	r.price = writeFile(t, filepath.Join(r.dir, "price.json"), fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"reported_usd",`+
		`"reserve":{"pico_per_call":9000,"applies_when":{"max_input_bytes":4000,"max_output_tokens":1000}}}]}`, model.RunnerProfileDigest(cliProfile)))
	r.report = filepath.Join(r.dir, "report.json")
	r.deps = extractDeps{
		Generator: func(string, bool) (morpheus.Generator, error) { r.genBuilt++; return cliGen{&r.genCalls}, nil },
		Now:       func() time.Time { return time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC) },
		Run: func(ctx context.Context, req extractRequest, p io.Writer) (report.Report, error) {
			r.runCalls++
			r.gotRun = append(r.gotRun, req)
			if r.runFn != nil {
				return r.runFn(ctx, req, p)
			}
			return report.Report{ReportVersion: 1, Command: req.Command, Status: "ok"}, nil
		},
		Status: func(ctx context.Context, req extractRequest) (report.Report, error) {
			r.statusCalls++
			r.gotRun = append(r.gotRun, req)
			return report.Report{ReportVersion: 1, Command: "status", Status: "ok"}, nil
		},
	}
	return r
}

func (r *rig) do(args ...string) (stdout, stderr string, err error) {
	r.t.Helper()
	var out, errOut bytes.Buffer
	full := append([]string{"--data", r.data}, args...)
	err = executeWith(full, &out, &errOut, r.deps)
	return out.String(), errOut.String(), err
}

func (r *rig) runArgs(extra ...string) []string {
	return append([]string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--config", r.subCfg, "--ledger", "L1", "--max-calls", "5"}, extra...)
}

func (r *rig) metArgs(extra ...string) []string {
	return append([]string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--config", r.metCfg, "--ledger", "L1", "--price-table", r.price, "--max-usd", "1.5"}, extra...)
}

func codeOf(t *testing.T, err error) int {
	t.Helper()
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("want *exitError, got %T %v", err, err)
	}
	return ee.Code
}

type errBody struct {
	ReportVersion int `json:"report_version"`
	Error         struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	} `json:"error"`
}

func oneJSON(t *testing.T, s string, v any) {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(s))
	if err := d.Decode(v); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, s)
	}
	if _, err := d.Token(); err != io.EOF {
		t.Fatalf("stdout must hold exactly one JSON document: %s", s)
	}
}

func (r *rig) refused(args []string, wantReason string) {
	r.t.Helper()
	out, _, err := r.do(args...)
	if got := codeOf(r.t, err); got != 2 {
		r.t.Fatalf("%v: exit %d, want 2 (%v)", args, got, err)
	}
	var b errBody
	oneJSON(r.t, out, &b)
	if b.ReportVersion != 1 || b.Error.Code == "" {
		r.t.Fatalf("error body: %s", out)
	}
	if wantReason != "" && b.Error.Reason != wantReason {
		r.t.Fatalf("%v: reason %q, want %q", args, b.Error.Reason, wantReason)
	}
	if r.runCalls+r.statusCalls != 0 {
		r.t.Fatalf("%v: the driver was reached before the refusal", args)
	}
	if _, e := os.Stat(r.data); !os.IsNotExist(e) {
		r.t.Fatalf("%v: a refusal before admission created the data directory", args)
	}
}

func TestExitCodeMapping(t *testing.T) {
	if exitCode(nil) != 0 || exitCode(errors.New("x")) != 1 || exitCode(&exitError{Code: 2, Msg: "m"}) != 2 || exitCode(&exitError{Code: 3}) != 3 ||
		exitCode(fmt.Errorf("wrap: %w", &exitError{Code: 3})) != 3 {
		t.Fatal("exit code mapping")
	}
}

func TestExtractHelpIsSideEffectFreeAndDocumented(t *testing.T) {
	want := map[string][]string{
		"extract":        {"run", "status", "queue", "resume", "batch"},
		"extract run":    {"--space", "--scope-file", "--config", "--ledger", "--price-table", "--max-calls", "--max-usd", "--allow-hosted", "--concurrency", "--report", "--timeout", "--call-timeout", "--job", "exit", "unsupported_mode"},
		"extract resume": {"--space", "--job", "--report", "pins"},
		"extract status": {"--space", "--job", "read-only", "migrat"},
		"extract queue":  {"--space", "--job", "--report", "read-only", "quality_checked=false", "eligible_windows", "Exit"},
	}
	for name, subs := range want {
		for _, h := range []string{"--help", "-h"} {
			r := newRig(t)
			args := append([]string{}, strings.Fields(name)...)
			out, errOut, err := r.do(append(args, h)...)
			if err != nil || errOut != "" || out == "" {
				t.Fatalf("%s %s: %v %q", name, h, err, errOut)
			}
			for _, s := range subs {
				if !strings.Contains(out, s) {
					t.Errorf("%s help lacks %q", name, s)
				}
			}
			if _, e := os.Stat(r.data); !os.IsNotExist(e) {
				t.Fatalf("%s %s touched the data dir", name, h)
			}
			if r.runCalls+r.statusCalls+r.genBuilt != 0 {
				t.Fatalf("%s %s reached a dependency", name, h)
			}
		}
	}
	r := newRig(t)
	out, _, _ := r.do("--help")
	if !strings.Contains(out, "extract {run|status|queue|resume|batch}") {
		t.Fatal("root help must list the extract group")
	}
}

func TestRunRefusalsAreExit2BeforeAnyStoreWrite(t *testing.T) {
	r := newRig(t)
	f := func(rest ...string) []string { return append([]string{"extract", "run"}, rest...) }
	_ = f
	base := r.runArgs()
	cases := []struct {
		name   string
		args   []string
		reason string
	}{
		{"concurrency 0", r.runArgs("--concurrency", "0"), ""},
		{"concurrency 33", r.runArgs("--concurrency", "33"), ""},
		{"retry", r.runArgs("--retry"), "unsupported_mode"},
		{"retry-stale", r.runArgs("--retry-stale"), "unsupported_mode"},
		{"enable-replacement", r.runArgs("--enable-replacement"), "unsupported_mode"},
		{"unknown flag", r.runArgs("--bogus", "1"), ""},
		{"positional", r.runArgs("extra"), ""},
		{"negative timeout", r.runArgs("--timeout", "-1s"), ""},
		{"zero call timeout", r.runArgs("--call-timeout", "0s"), ""},
		{"subscription with max-usd", r.runArgs("--max-usd", "1"), ""},
		{"subscription without max-calls", []string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--config", r.subCfg, "--ledger", "L1"}, ""},
		{"zero max-calls", append(append([]string{}, base[:len(base)-1]...), "0"), ""},
		{"non-numeric max-calls", append(append([]string{}, base[:len(base)-1]...), "x"), ""},
		{"subscription with price table", r.runArgs("--price-table", r.price), ""},
		{"metered with max-calls", r.metArgs("--max-calls", "5"), ""},
		{"metered without max-usd", []string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--config", r.metCfg, "--ledger", "L1", "--price-table", r.price}, ""},
		{"metered without price table", []string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--config", r.metCfg, "--ledger", "L1", "--max-usd", "1"}, ""},
		{"max-usd not decimal", append(append([]string{}, r.metArgs()[:len(r.metArgs())-1]...), "1e3"), ""},
		{"max-usd negative", append(append([]string{}, r.metArgs()[:len(r.metArgs())-1]...), "-1"), ""},
		{"max-usd zero", append(append([]string{}, r.metArgs()[:len(r.metArgs())-1]...), "0"), ""},
		{"missing space", []string{"extract", "run", "--scope-file", r.scope, "--config", r.subCfg, "--ledger", "L1", "--max-calls", "5"}, ""},
		{"missing scope-file", []string{"extract", "run", "--space", "sp", "--config", r.subCfg, "--ledger", "L1", "--max-calls", "5"}, ""},
		{"missing config", []string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--ledger", "L1", "--max-calls", "5"}, ""},
		{"missing ledger", []string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--config", r.subCfg, "--max-calls", "5"}, ""},
		{"config file absent", []string{"extract", "run", "--space", "sp", "--scope-file", r.scope, "--config", filepath.Join(r.dir, "none.json"), "--ledger", "L1", "--max-calls", "5"}, ""},
		{"scope file absent", []string{"extract", "run", "--space", "sp", "--scope-file", filepath.Join(r.dir, "none.txt"), "--config", r.subCfg, "--ledger", "L1", "--max-calls", "5"}, ""},
		{"report dir absent", r.runArgs("--report", filepath.Join(r.dir, "no", "such", "report.json")), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r.refused(c.args, c.reason)
		})
	}
	if r.genCalls != 0 {
		t.Fatal("a refused invocation ran the generator")
	}
}

func TestRunRefusesPriceTableWithoutThePinnedProfile(t *testing.T) {
	r := newRig(t)
	other := runner.Profile{Kind: "fake", Model: "other-model", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}
	bad := writeFile(t, filepath.Join(r.dir, "p2.json"), fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"reported_usd",`+
		`"reserve":{"pico_per_call":9000,"applies_when":{"max_input_bytes":4000,"max_output_tokens":1000}}}]}`, model.RunnerProfileDigest(other)))
	args := r.metArgs()
	for i, a := range args {
		if a == r.price {
			args[i] = bad
		}
	}
	r.refused(args, "budget_unknown")
}

func TestRunRefusesAPriceReserveOutsideTheRequestLimits(t *testing.T) {
	r := newRig(t)
	narrow := writeFile(t, filepath.Join(r.dir, "p3.json"), fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"reported_usd",`+
		`"reserve":{"pico_per_call":9000,"applies_when":{"max_input_bytes":100,"max_output_tokens":10}}}]}`, model.RunnerProfileDigest(cliProfile)))
	args := r.metArgs()
	for i, a := range args {
		if a == r.price {
			args[i] = narrow
		}
	}
	r.refused(args, "budget_unknown")
}

func TestC01MeteredRunPassesPreflightWithoutMaxCalls(t *testing.T) {
	r := newRig(t)
	out, _, err := r.do(r.metArgs("--job", "job-9", "--allow-hosted", "--concurrency", "1")...)
	if err != nil {
		t.Fatal(err)
	}
	var rep report.Report
	oneJSON(t, out, &rep)
	if r.runCalls != 1 {
		t.Fatalf("run calls %d", r.runCalls)
	}
	q := r.gotRun[0]
	if q.Command != "run" || q.Space != "sp" || q.JobID != "job-9" || q.LedgerID != "L1" || !q.AllowHosted || q.Concurrency != 1 || q.DataDir != r.data {
		t.Fatalf("request: %+v", q)
	}
	b := q.Budget
	if b == nil || b.Mode != model.BudgetMetered || b.MaxCalls != nil || b.MaxMeteredPico == nil || *b.MaxMeteredPico != 1_500_000_000_000 || b.MaxCallsPerWork != 2 {
		t.Fatalf("budget: %+v", b)
	}
	if q.Price == nil || len(q.Price.PriceTableID()) != 64 || q.Config == nil || q.Generator == nil || q.Now.IsZero() {
		t.Fatalf("pins missing: %+v", q)
	}
	if got := fmt.Sprint(q.Scope); got != "[conv-a conv-b conv-c]" {
		t.Fatalf("scope %s", got)
	}
	if q.Config.Config.RunnerProfileID != model.RunnerProfileDigest(cliProfile) {
		t.Fatal("the profile must come from the injected generator, not the file")
	}
	if r.genBuilt != 1 {
		t.Fatalf("generator built %d times", r.genBuilt)
	}
}

func TestSubscriptionRunCarriesCallCapAndNoPrice(t *testing.T) {
	r := newRig(t)
	if _, _, err := r.do(r.runArgs()...); err != nil {
		t.Fatal(err)
	}
	q := r.gotRun[0]
	if q.JobID != "" || q.Price != nil || q.Budget.Mode != model.BudgetSubscription || q.Budget.MaxCalls == nil || *q.Budget.MaxCalls != 5 || q.Budget.MaxMeteredPico != nil {
		t.Fatalf("%+v %+v", q, q.Budget)
	}
}

func TestExitCodesFollowTheReport(t *testing.T) {
	r := newRig(t)
	holes := report.Report{ReportVersion: 1, Command: "run", Status: "holes", Holes: []report.Hole{{ConversationID: "conv-a", Class: "unknown"}}}
	r.runFn = func(context.Context, extractRequest, io.Writer) (report.Report, error) { return holes, nil }
	out, _, err := r.do(r.runArgs("--report", r.report)...)
	if codeOf(t, err) != 3 {
		t.Fatalf("holes must exit 3: %v", err)
	}
	var rep report.Report
	oneJSON(t, out, &rep)
	if len(rep.Holes) != 1 {
		t.Fatalf("the report must still be printed on exit 3: %s", out)
	}
	if b, e := os.ReadFile(r.report); e != nil || strings.TrimSpace(string(b)) != strings.TrimSpace(out) {
		t.Fatalf("--report file must equal stdout: %v", e)
	}

	r.runFn = func(context.Context, extractRequest, io.Writer) (report.Report, error) {
		return report.Report{ReportVersion: 1, Status: "ok"}, nil
	}
	if _, _, err := r.do(r.runArgs()...); err != nil {
		t.Fatalf("no holes must exit 0: %v", err)
	}

	r.runFn = func(context.Context, extractRequest, io.Writer) (report.Report, error) {
		return report.Report{}, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	out, _, err = r.do(r.runArgs()...)
	var b errBody
	oneJSON(t, out, &b)
	if codeOf(t, err) != 2 || b.Error.Reason != "unsupported_mode" {
		t.Fatalf("a refusal before admission is exit 2: %v %s", err, out)
	}

	r.runFn = func(context.Context, extractRequest, io.Writer) (report.Report, error) {
		return report.Report{}, errors.New("disk exploded SECRET-DETAIL")
	}
	out, _, err = r.do(r.runArgs()...)
	b = errBody{}
	oneJSON(t, out, &b)
	if codeOf(t, err) != 1 || b.Error.Code == "" {
		t.Fatalf("other failures are exit 1 with a JSON error body: %v %s", err, out)
	}
	r.runFn = func(context.Context, extractRequest, io.Writer) (report.Report, error) {
		return report.Report{}, context.Canceled
	}
	if _, _, err = r.do(r.runArgs()...); codeOf(t, err) != 1 {
		t.Fatalf("cancellation is exit 1: %v", err)
	}
}

func TestProgressGoesToStderrAndStdoutIsOneJSON(t *testing.T) {
	r := newRig(t)
	r.runFn = func(_ context.Context, _ extractRequest, p io.Writer) (report.Report, error) {
		fmt.Fprintln(p, "window 1 of 3 done")
		return report.Report{ReportVersion: 1, Status: "ok"}, nil
	}
	out, errOut, err := r.do(r.runArgs()...)
	if err != nil {
		t.Fatal(err)
	}
	var rep report.Report
	oneJSON(t, out, &rep)
	if !strings.Contains(errOut, "window 1 of 3") || strings.Contains(out, "window 1 of 3") {
		t.Fatalf("progress placement: stdout=%q stderr=%q", out, errOut)
	}
}

func TestTimeoutBecomesAContextDeadline(t *testing.T) {
	r := newRig(t)
	var has bool
	r.runFn = func(ctx context.Context, _ extractRequest, _ io.Writer) (report.Report, error) {
		_, has = ctx.Deadline()
		return report.Report{ReportVersion: 1, Status: "ok"}, nil
	}
	if _, _, err := r.do(r.runArgs("--timeout", "30s")...); err != nil || !has {
		t.Fatalf("deadline=%v err=%v", has, err)
	}
}

func TestReportFileIsPrivateAtomicAndReplacesAnOldOne(t *testing.T) {
	r := newRig(t)
	writeFile(t, r.report, "OLD")
	if _, _, err := r.do(r.runArgs("--report", r.report)...); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(r.report)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("report mode: %v %v", st, err)
	}
	b, _ := os.ReadFile(r.report)
	var rep report.Report
	oneJSON(t, string(b), &rep)
	es, _ := os.ReadDir(r.dir)
	for _, e := range es {
		if strings.Contains(e.Name(), "tmp") || strings.HasSuffix(e.Name(), ".part") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestScopeFileRules(t *testing.T) {
	r := newRig(t)
	for name, content := range map[string]string{
		"empty":     "",
		"blank":     "\n\n",
		"duplicate": "a\nb\na\n",
		"control":   "a\x00b\n",
		"too long":  strings.Repeat("x", 300) + "\n",
		"bad utf8":  "a\xff\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := writeFile(t, filepath.Join(r.dir, "s.txt"), content)
			args := r.runArgs()
			for i, a := range args {
				if a == r.scope {
					args[i] = p
				}
			}
			r.refused(args, "")
		})
	}
	p := writeFile(t, filepath.Join(r.dir, "ok.txt"), "z\r\ny\n")
	args := r.runArgs()
	for i, a := range args {
		if a == r.scope {
			args[i] = p
		}
	}
	if _, _, err := r.do(args...); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(r.gotRun[0].Scope); got != "[z y]" {
		t.Fatalf("CRLF scope %s", got)
	}
}

func TestResumeNeedsNoConfigRunnerPromptOrPriceFiles(t *testing.T) {
	r := newRig(t)
	for _, f := range []string{"prompt.txt", "schema.json", "runner.json", "sub.json", "met.json", "price.json", "scope.txt"} {
		os.Remove(filepath.Join(r.dir, f))
	}
	if _, _, err := r.do("extract", "resume", "--space", "sp", "--job", "job-1"); err != nil {
		t.Fatal(err)
	}
	q := r.gotRun[0]
	if q.Command != "resume" || q.JobID != "job-1" || q.Config != nil || q.Generator != nil || q.Budget != nil || q.Price != nil || r.genBuilt != 0 {
		t.Fatalf("resume must run from the job pins alone: %+v", q)
	}
}

func TestResumeAndStatusRequireSpaceAndJob(t *testing.T) {
	r := newRig(t)
	for _, c := range [][]string{
		{"extract", "resume", "--job", "j"}, {"extract", "resume", "--space", "sp"},
		{"extract", "status", "--job", "j"}, {"extract", "status", "--space", "sp"},
		{"extract", "resume", "--space", "sp", "--job", "j", "--concurrency", "33"},
		{"extract", "resume", "--space", "sp", "--job", "j", "--retry"},
		{"extract", "resume", "--space", "sp", "--job", "j", "--enable-replacement"},
		{"extract", "status", "--space", "sp", "--job", "j", "--config", r.subCfg},
		{"extract", "status", "--space", "sp", "--job", "j", "--max-calls", "1"},
		{"extract", "frobnicate"},
		{"extract"},
	} {
		t.Run(strings.Join(c, " "), func(t *testing.T) { r.refused(c, "") })
	}
}

func TestResumeOverridesAreValidatedAgainstTheJobNotRequired(t *testing.T) {
	r := newRig(t)
	if _, _, err := r.do("extract", "resume", "--space", "sp", "--job", "j", "--config", r.metCfg, "--ledger", "L1", "--price-table", r.price, "--max-usd", "2", "--allow-hosted"); err != nil {
		t.Fatal(err)
	}
	q := r.gotRun[0]
	if q.Config == nil || q.Generator == nil || q.Price == nil || q.Budget == nil || q.Budget.Mode != model.BudgetMetered || q.LedgerID != "L1" {
		t.Fatalf("overrides must be passed on for comparison with the pins: %+v", q)
	}
	// An override that is itself invalid is still a pre-admission refusal.
	r2 := newRig(t)
	r2.refused([]string{"extract", "resume", "--space", "sp", "--job", "j", "--config", filepath.Join(r2.dir, "none.json")}, "")
}

func TestStatusUsesTheReadOnlyHookAndNeverTheRunner(t *testing.T) {
	r := newRig(t)
	out, _, err := r.do("extract", "status", "--space", "sp", "--job", "job-1", "--report", r.report)
	if err != nil {
		t.Fatal(err)
	}
	var rep report.Report
	oneJSON(t, out, &rep)
	if r.statusCalls != 1 || r.runCalls != 0 || r.genBuilt != 0 || r.gotRun[0].Command != "status" || r.gotRun[0].JobID != "job-1" {
		t.Fatalf("status wiring: status=%d run=%d gen=%d %+v", r.statusCalls, r.runCalls, r.genBuilt, r.gotRun)
	}
	if _, e := os.Stat(r.report); e != nil {
		t.Fatal("status must honour --report")
	}
}

func TestProductionStatusRefusesAMissingStoreWithoutCreatingIt(t *testing.T) {
	data := filepath.Join(t.TempDir(), "never")
	var out, errOut bytes.Buffer
	err := executeWith([]string{"--data", data, "extract", "status", "--space", "sp", "--job", "j"}, &out, &errOut, prodExtractDeps())
	if codeOf(t, err) != 2 {
		t.Fatalf("a missing store is a refusal (exit 2): %v", err)
	}
	var b errBody
	oneJSON(t, out.String(), &b)
	if b.Error.Code == "" {
		t.Fatalf("error body: %s", out.String())
	}
	if _, e := os.Stat(data); !os.IsNotExist(e) {
		t.Fatal("status created the data directory")
	}
}

func TestProductionStatusRefusesAnOldSchemaNamingTheWriteCommand(t *testing.T) {
	data := t.TempDir()
	var out, errOut bytes.Buffer
	makeStore(t, data)
	lowerUserVersion(t, data)
	before, _ := os.ReadFile(filepath.Join(data, "minerva.db"))
	out.Reset()
	err := executeWith([]string{"--data", data, "extract", "status", "--space", "sp", "--job", "j"}, &out, &errOut, prodExtractDeps())
	if codeOf(t, err) != 2 || !strings.Contains(out.String(), "minerva extract resume") {
		t.Fatalf("old schema: %v %s", err, out.String())
	}
	after, _ := os.ReadFile(filepath.Join(data, "minerva.db"))
	if !bytes.Equal(before, after) {
		t.Fatal("status modified the old database")
	}
}

func TestRefusalsNeverEchoFileContents(t *testing.T) {
	r := newRig(t)
	writeFile(t, filepath.Join(r.dir, "schema.json"), `{"type":"SECRET-FILE-CONTENT"}`)
	out, errOut, err := r.do(r.runArgs()...)
	if codeOf(t, err) != 2 {
		t.Fatalf("%v", err)
	}
	for _, s := range []string{out, errOut, err.Error()} {
		if strings.Contains(s, "SECRET-FILE-CONTENT") {
			t.Fatalf("a refusal echoed file contents: %s", s)
		}
	}
	r2 := newRig(t)
	r2.runFn = func(context.Context, extractRequest, io.Writer) (report.Report, error) {
		return report.Report{}, errors.New("backend said SECRET-DETAIL")
	}
	out, errOut, err = r2.do(r2.runArgs()...)
	for _, s := range []string{out, errOut, err.Error()} {
		if strings.Contains(s, "SECRET-DETAIL") {
			t.Fatalf("an internal error detail leaked: %s", s)
		}
	}
}

func TestGeneratorReceivesRunnerConfigAndHostedFlag(t *testing.T) {
	r := newRig(t)
	var gotPath string
	var gotHosted bool
	r.deps.Generator = func(p string, h bool) (morpheus.Generator, error) {
		gotPath, gotHosted = p, h
		return cliGen{&r.genCalls}, nil
	}
	if _, _, err := r.do(r.runArgs("--allow-hosted")...); err != nil {
		t.Fatal(err)
	}
	if gotPath != filepath.Join(r.dir, "runner.json") || !gotHosted {
		t.Fatalf("runner config path %q hosted=%v (paths in the config are relative to the config file)", gotPath, gotHosted)
	}
	sum := sha256.Sum256([]byte("x"))
	_ = hex.EncodeToString(sum[:])
}

func TestExtractPassesBoundedConcurrency(t *testing.T) {
	for _, k := range []string{"1", "8", "16", "32"} {
		r := newRig(t)
		if _, _, err := r.do(r.runArgs("--concurrency", k)...); err != nil {
			t.Fatalf("K%s: %v", k, err)
		}
		if len(r.gotRun) != 1 || fmt.Sprint(r.gotRun[0].Concurrency) != k {
			t.Fatalf("K%s not passed", k)
		}
	}
}
