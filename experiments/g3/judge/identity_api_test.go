package judge_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

// Slice C (RFC-014 anthropic backend, A12 + R5): the judge on the Anthropic Messages API. Every
// backend here is a fake that never leaves the process; no key, no network.

const (
	haikuSettings = `{"provider":"anthropic","model":"claude-haiku-5-5","reasoning_effort":"medium","schema_mode":"native","max_output_tokens":8192,"api_key_env":"MINERVA_ANTHROPIC_API_KEY"}`
	// the same effective profile written differently: another settings digest, same semantics
	haikuSettingsReformatted = `{ "api_key_env": "MINERVA_ANTHROPIC_API_KEY", "max_output_tokens": 8192, "schema_mode": "native", "reasoning_effort": "medium", "model": "claude-haiku-5-5", "provider": "anthropic" }`
	sonnetSettings           = `{"provider":"anthropic","model":"claude-sonnet-5-5","reasoning_effort":"high","schema_mode":"native","max_output_tokens":8192,"api_key_env":"MINERVA_ANTHROPIC_API_KEY"}`

	// the identity of the CLI judge and of the plan built from it with the v1 policy files (legacy
	// golden: rebuilt from the v1 policy hashes in TestCLIJudgeV1IdentityIsStillReproducible)
	legacyV1CLIJudgeID = "cf53fe914934f887adb394f0db46cbe9b59ba310a8098ba0abee71e56c7413ea"
	legacyV1CLIPlanID  = "1ab88c19ab961c1085bdb9842b0a100a5b7cedb4e6bf3c5731514c93550245a8"
	// the same two under the v2 policy files (legacy golden: reproduced in TestJ3OnlyThePromptSetMoves...)
	legacyV2CLIJudgeID = "7455d9fa3df6d8d7ed262738875242a6ed079fd61b435fff097a07ab2e8c75e4"
	legacyV2CLIPlanID  = "d653d1eaf1032a6ff101fa4cc74ae4e10cb270f21c01a2e9868092f11c4e2707"
	// the same two under the active v3 policy files (golden)
	goldenCLIJudgeID = "0eb456718a2ea9587ce5d69b901ddcd988b956b553a6e79246b754bf71ecc35a"
	goldenCLIPlanID  = "413eda71d67a14cdfdbc244086099d26ce9c9900380be761c89dd9151627900b"
)

func apiProfile(modelName, effort string) runner.Profile {
	return runner.Profile{Kind: "anthropic", BaseURL: "https://api.anthropic.com", Model: modelName, MaxOutputTokens: 8192,
		JSONSchemaMode: runner.SchemaModeNative, ReasoningEffort: effort, AdapterVersion: "anthropic/2", APIVersion: "2026-10-21", Thinking: "adaptive-omitted"}
}

func haikuProfile() runner.Profile  { return apiProfile("claude-haiku-5-5", "medium") }
func sonnetProfile() runner.Profile { return apiProfile("claude-sonnet-5-5", "high") }

// priceTable is a price-table/2 listing the given profiles at their hard reserve.
func priceTable(t testing.TB, ps ...runner.Profile) []byte {
	t.Helper()
	var entries []string
	for _, p := range ps {
		e, err := pricetable.AnthropicEntryJSON(model.RunnerProfileDigest(p), p.Model, judge.MaxInputBytes, int64(p.MaxOutputTokens))
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, string(e))
	}
	return []byte(`{"version":"price-table/2","entries":[` + strings.Join(entries, ",") + `]}`)
}

func tableOf(t testing.TB, raw []byte) *pricetable.Table {
	t.Helper()
	tb, err := pricetable.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func reserveOf(t testing.TB, p runner.Profile) int64 {
	t.Helper()
	r, err := pricetable.HardReservePico(p.Model, int64(p.MaxOutputTokens))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const usd = 1_000_000_000_000

func anthropicFunding(t testing.TB) rundb.Funding {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "anthropic-budget")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: filepath.Join(dir, "ledger.jsonl")}
}

// apiJudge is a fake generator that reports an Anthropic profile.
type apiJudge struct {
	*fakeJudge
	prof runner.Profile
}

func (a apiJudge) Profile() runner.Profile { return a.prof }

func newAPIJudge(p runner.Profile) apiJudge { return apiJudge{newFakeJudge(), p} }

func basis(c runner.BillingCertainty, evidence string) *runner.BillingBasis {
	return &runner.BillingBasis{Certainty: c, Policy: "anthropic-refusal-billing/2026-11-10", Evidence: evidence}
}

func apiUsage(b *runner.BillingBasis) runner.Usage {
	one, in, out, zero := int64(1), int64(700), int64(40), int64(0)
	return runner.Usage{AdapterAttempts: 1, ProviderRequests: &one, InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero, CacheWriteTokens: &zero, Billing: b}
}

func apiOK(verdict string) runner.Completion {
	return runner.Completion{Status: runner.StatusOK, Content: verdictJSON(verdict), Usage: apiUsage(basis(runner.BillingChargeable, runner.EvidenceStopOK))}
}

func apiFail(code runner.ErrorCode, b *runner.BillingBasis) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: code, Usage: apiUsage(b)}
}

func apiRefusalFree() runner.Completion {
	c := apiFail(runner.CodeRefusal, basis(runner.BillingFreeProven, runner.EvidenceRefusalEarlyFree))
	zero := int64(0)
	c.Usage.OutputTokens = &zero
	return c
}

// apiWorld is a world whose judge identity is the API profile's settings bytes.
func apiWorld(t testing.TB, nq int, settings string) *world {
	t.Helper()
	w := newWorld(t, nq)
	w.id = judge.DefaultIdentity([]byte(settings))
	return w
}

func apiOpts(t testing.TB, settings string, f rundb.Funding, capPico int64, table []byte) judge.RunOptions {
	t.Helper()
	o := opts(t)
	o.LedgerPath = ""
	o.ProfileBytes = []byte(settings)
	o.Funding, o.StageCapPico, o.PriceTable = f, capPico, table
	return o
}

func pricedPlan(t testing.TB, w *world, p runner.Profile, table []byte) (judge.JudgePlan, []judge.BlindPacket) {
	t.Helper()
	plan, ps := w.build(t)
	b, err := judge.BindPricing(p, table)
	if err != nil {
		t.Fatalf("BindPricing: %v", err)
	}
	return plan.WithPricing(b), ps
}

// ---- R5: identity ----

func TestCLIJudgeIDActiveV3Golden(t *testing.T) {
	if id := judge.DefaultIdentity([]byte(`{"profile":"haiku"}`)).ID(); string(id) != goldenCLIJudgeID {
		t.Fatalf("CLI judge id changed: %s", id)
	}
	w := newWorld(t, 2)
	plan, _ := w.build(t)
	if string(plan.JudgePlanID) != goldenCLIPlanID || plan.Pricing != nil {
		t.Fatalf("a plan without pricing changed: %s %+v", plan.JudgePlanID, plan.Pricing)
	}
	b, _ := json.Marshal(plan)
	if strings.Contains(string(b), "Pricing") {
		t.Fatal("a CLI plan serializes a pricing member")
	}
}

// The v1 goldens stay meaningful: the v1 policy hashes reproduce them.
func TestCLIJudgeV1IdentityIsStillReproducible(t *testing.T) {
	if id := v1Identity([]byte(`{"profile":"haiku"}`)).ID(); string(id) != legacyV1CLIJudgeID {
		t.Fatalf("v1 judge id: %s", id)
	}
	w := newWorld(t, 2)
	w.id = v1Identity(profileBytes)
	plan, _ := w.build(t)
	if string(plan.JudgePlanID) != legacyV1CLIPlanID {
		t.Fatalf("v1 plan id: %s", plan.JudgePlanID)
	}
}

func TestAPIProfileChangesJudgeIdentity(t *testing.T) {
	cli := judge.DefaultIdentity([]byte(`{"profile":"haiku"}`))
	api := judge.DefaultIdentity([]byte(haikuSettings))
	if api.RunnerProfileSHA != ident.HashBytes([]byte(haikuSettings)) {
		t.Fatal("RunnerProfileSHA must stay the SHA of the exact profile bytes")
	}
	if api.ID() == cli.ID() || api.RunnerProfileSHA == cli.RunnerProfileSHA {
		t.Fatal("CLI -> API did not change the judge identity")
	}
	a2, c2 := api, cli
	a2.RunnerProfileSHA, c2.RunnerProfileSHA = "", ""
	if a2 != c2 {
		t.Fatalf("only the profile may differ between the two identities:\n%+v\n%+v", a2, c2)
	}
	// a new identity is a new plan and new task keys: nothing of the CLI judge is reused
	wc, wa := newWorld(t, 1), apiWorld(t, 1, haikuSettings)
	pc, _ := wc.build(t)
	pa, _ := wa.build(t)
	if pc.JudgePlanID == pa.JudgePlanID {
		t.Fatal("same plan id for CLI and API judge")
	}
	for _, k := range pa.JudgeTaskIDs {
		for _, o := range pc.JudgeTaskIDs {
			if k == o {
				t.Fatal("judge task key shared between the CLI and the API judge")
			}
		}
	}
}

func TestAPIJudgeIDDiffers(t *testing.T) {
	ids := map[ident.SHA256]string{}
	for name, s := range map[string]string{"haiku": haikuSettings, "reformatted": haikuSettingsReformatted, "sonnet": sonnetSettings, "cli": `{"profile":"haiku"}`} {
		id := judge.DefaultIdentity([]byte(s)).ID()
		if prev, dup := ids[id]; dup {
			t.Fatalf("%s and %s share a judge id", name, prev)
		}
		ids[id] = name
	}
}

func TestRetryWhitelistExcludesRefusalAndUnknownOutcome(t *testing.T) {
	got := judge.RetryWhitelist()
	if len(got) == 0 {
		t.Fatal("empty whitelist")
	}
	for _, c := range got {
		if c == string(runner.CodeRefusal) || c == string(runner.CodeUnknownOutcome) || c == string(runner.CodeTruncated) || c == string(runner.CodeCancelled) {
			t.Errorf("%q must never be retried", c)
		}
	}
	// the policy text is part of the identity: the API judge shares the CLI judge's retry policy
	if judge.DefaultIdentity([]byte(haikuSettings)).RetryPolicySHA != judge.DefaultIdentity([]byte(`{"profile":"haiku"}`)).RetryPolicySHA {
		t.Fatal("retry policy digest differs between the CLI and the API judge")
	}
}

func TestPricingLookupUsesSemanticDigest(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	b1, err := judge.BindPricing(p, table)
	if err != nil {
		t.Fatalf("BindPricing: %v", err)
	}
	if b1.SemanticProfileDigest != model.RunnerProfileDigest(p) || b1.PriceTableID != tableOf(t, table).PriceTableID() {
		t.Fatalf("binding %+v is not the semantic digest and the table id", b1)
	}
	// two settings files with the same effective profile: two judge ids, one pricing binding
	idA, idB := judge.DefaultIdentity([]byte(haikuSettings)), judge.DefaultIdentity([]byte(haikuSettingsReformatted))
	if idA.ID() == idB.ID() {
		t.Fatal("different settings bytes must give different judge ids")
	}
	b2, err := judge.BindPricing(p, table)
	if err != nil || b2 != b1 {
		t.Fatalf("pricing depends on the settings bytes: %+v %v", b2, err)
	}
	// a different effective profile has no entry, even with an identical judge model name
	other := p
	other.ReasoningEffort = "high"
	if _, err := judge.BindPricing(other, table); err == nil {
		t.Fatal("a profile missing from the table was priced")
	}
	// a legacy price-table/1 reserve cannot stand in for the hard reserve of an API judge
	if _, err := judge.BindPricing(p, []byte(`{"version":"price-table/1","entries":[]}`)); err == nil {
		t.Fatal("an empty table was accepted")
	}
	// the binding lives beside the identity: the judge id is unchanged, the plan id is not, and a
	// tampered binding no longer verifies
	w := apiWorld(t, 1, haikuSettings)
	bare, _ := w.build(t)
	plan, _ := pricedPlan(t, w, p, table)
	if plan.Judge.ID() != bare.Judge.ID() || plan.JudgePlanID == bare.JudgePlanID || plan.Verify() != nil || plan.Pricing == nil || *plan.Pricing != b1 {
		t.Fatalf("pricing binding handling: %+v", plan.Pricing)
	}
	forged := plan
	pr := *plan.Pricing
	pr.PriceTableID = strings.Repeat("0", 64)
	forged.Pricing = &pr
	if forged.Verify() == nil {
		t.Fatal("a forged pricing binding verifies")
	}
}

func TestPricingBindingIsCheckedBeforeAnyCall(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 1, haikuSettings)
	plan, ps := pricedPlan(t, w, p, table)
	f := anthropicFunding(t)
	o := apiOpts(t, haikuSettings, f, 10*usd, table)
	dir := t.TempDir()
	b := newAPIJudge(p)
	if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
		t.Fatalf("Register: %v", err)
	}
	other := haikuProfile()
	other.MaxOutputTokens = 4096
	bo := newAPIJudge(other)
	if _, err := judge.Run(context.Background(), dir, bo, plan, ps, w.sel, o); ident.CodeOf(err) != ident.CodeIdentityDrift || bo.callCount() != 0 {
		t.Fatalf("backend profile outside the binding: %v (%d calls)", err, bo.callCount())
	}
	o2 := o
	o2.PriceTable = priceTable(t, p, sonnetProfile())
	if _, err := judge.Run(context.Background(), dir, b, plan, ps, w.sel, o2); ident.CodeOf(err) != ident.CodeIdentityDrift || b.callCount() != 0 {
		t.Fatalf("another price table: %v (%d calls)", err, b.callCount())
	}
}

// ---- funding wiring ----

func TestAPIJudgeFundingIsValidatedBeforeAnyWrite(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 1, haikuSettings)
	plan, ps := pricedPlan(t, w, p, table)
	f := anthropicFunding(t)
	good := apiOpts(t, haikuSettings, f, 10*usd, table)
	b := newAPIJudge(p)
	cases := map[string]func(o *judge.RunOptions){
		"legacy ledger beside anthropic funding": func(o *judge.RunOptions) { o.LedgerPath = filepath.Join(t.TempDir(), "g3.jsonl") },
		"no stage cap":                           func(o *judge.RunOptions) { o.StageCapPico = 0 },
		"cap below one reserve":                  func(o *judge.RunOptions) { o.StageCapPico = reserveOf(t, p) - 1 },
		"no price table":                         func(o *judge.RunOptions) { o.PriceTable = nil },
		"no funding":                             func(o *judge.RunOptions) { o.Funding = rundb.Funding{} },
		"g3 funding for a priced judge":          func(o *judge.RunOptions) { o.Funding = rundb.Funding{Source: "g3-openai", LedgerPath: f.LedgerPath} },
		"cap above the credit":                   func(o *judge.RunOptions) { o.StageCapPico = 101 * usd },
	}
	for name, mut := range cases {
		o := good
		mut(&o)
		dir := t.TempDir()
		if err := judge.Register(dir, b, plan, ps, w.sel, o); err == nil {
			t.Errorf("%s: registered", name)
		}
		if _, err := os.Stat(f.LedgerPath); err == nil {
			t.Errorf("%s: wrote the anthropic ledger", name)
		}
	}
	// an unpriced (CLI) plan with anthropic funding is refused as well: no metered judge without a binding
	wc := newWorld(t, 1)
	cplan, cps := wc.build(t)
	oc := good
	oc.ProfileBytes = profileBytes
	if err := judge.Register(t.TempDir(), newFakeJudge(), cplan, cps, wc.sel, oc); err == nil {
		t.Error("an unpriced plan was funded")
	}
	if b.callCount() != 0 {
		t.Fatal("a refused registration called the judge")
	}
}

func TestAPIJudgeRunsMeteredInTheAnthropicLedgerOnly(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 1, haikuSettings)
	plan, ps := pricedPlan(t, w, p, table)
	f := anthropicFunding(t)
	o := apiOpts(t, haikuSettings, f, 10*usd, table)
	b := newAPIJudge(p)
	b.respond = func(string, int) runner.Completion { return apiOK("yes") }
	dir := t.TempDir()
	if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
		t.Fatal(err)
	}
	rep := run(t, dir, b, plan, ps, w, o)
	if rep.Yes != 5 || rep.Calls != 5 || rep.CallsCap != 705 || rep.Funding != "anthropic" || rep.Exposure == nil {
		t.Fatalf("report %+v", rep)
	}
	tb := tableOf(t, table)
	want, ok := tb.Cost(p, apiUsage(basis(runner.BillingChargeable, runner.EvidenceStopOK)))
	if !ok || rep.Exposure.SettledPico != 5*want || rep.Exposure.OpenReservePico != 0 || rep.Exposure.UnknownReservePico != 0 {
		t.Fatalf("exposure %+v want settled %d", rep.Exposure, 5*want)
	}
	raw, err := os.ReadFile(f.LedgerPath)
	if err != nil || strings.Count(string(raw), `"kind":"allocation"`) != 1 || !strings.Contains(string(raw), `"funding_source":"anthropic"`) || !strings.Contains(string(raw), `"cap_usd":"10"`) {
		t.Fatalf("anthropic ledger: %q %v", raw, err)
	}
	// resume replays: no call, no new money
	run(t, dir, b, plan, ps, w, o)
	if b.callCount() != 5 {
		t.Fatalf("resume called the judge: %d", b.callCount())
	}
	st, err := judge.Status(dir, plan)
	if err != nil || st.Yes != 5 {
		t.Fatalf("status %+v %v", st, err)
	}
	// the run.db scope refuses to be reopened under another ledger (a copied DB is identity drift)
	moved := o
	moved.Funding = anthropicFunding(t)
	if _, err := judge.Run(context.Background(), dir, b, plan, ps, w.sel, moved); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("moved ledger: %v", err)
	}
	// the stage cap is part of the identity too
	cap2 := o
	cap2.StageCapPico = 20 * usd
	if _, err := judge.Run(context.Background(), dir, b, plan, ps, w.sel, cap2); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("raised cap: %v", err)
	}
}

func TestAPIJudgeSettlesByBillingCertainty(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 1, haikuSettings)
	plan, ps := pricedPlan(t, w, p, table)
	by := map[string]string{}
	for i, l := range plan.Links {
		by[l.BlindID] = []string{"ok", "refusal-free", "refusal-billed", "refusal-uncertain", "unknown"}[i]
	}
	b := newAPIJudge(p)
	b.respond = func(blind string, n int) runner.Completion {
		switch by[blind] {
		case "refusal-free":
			return apiRefusalFree()
		case "refusal-billed":
			return apiFail(runner.CodeRefusal, basis(runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled))
		case "refusal-uncertain":
			return apiFail(runner.CodeRefusal, basis(runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory))
		case "unknown":
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{AdapterAttempts: 1, Billing: basis(runner.BillingUncertain, runner.EvidenceCancelledAfterSend)}}
		}
		return apiOK("yes")
	}
	f := anthropicFunding(t)
	o := apiOpts(t, haikuSettings, f, 20*usd, table)
	dir, _, _ := func() (string, int, int) {
		d := t.TempDir()
		if err := judge.Register(d, b, plan, ps, w.sel, o); err != nil {
			t.Fatal(err)
		}
		return d, 0, 0
	}()
	rep := run(t, dir, b, plan, ps, w, o)
	if b.callCount() != 5 {
		t.Fatalf("%d calls: refusal and unknown_outcome must never be retried", b.callCount())
	}
	tb := tableOf(t, table)
	okCost, _ := tb.Cost(p, apiUsage(basis(runner.BillingChargeable, runner.EvidenceStopOK)))
	billedCost, _ := tb.Cost(p, apiUsage(basis(runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled)))
	reserve := reserveOf(t, p)
	// chargeable books the tariff (twice), free_proven books zero, uncertain and unknown keep the reserve
	if rep.Exposure.SettledPico != okCost+billedCost || rep.Exposure.UnknownReservePico != 2*reserve || rep.Exposure.OpenReservePico != 0 {
		t.Fatalf("exposure %+v want settled %d unknown %d", rep.Exposure, okCost+billedCost, 2*reserve)
	}
	outs, _ := judge.Outcomes(dir, plan)
	c := stateCounts(t, outs)
	if c[judge.StateYes] != 1 || c[judge.StateFailed] != 3 || c[judge.StateUnknown] != 1 || c[judge.StateNo] != 0 {
		t.Fatalf("outcome states %v", c)
	}
	// the typed billing basis survives the durable round trip
	for _, x := range outs {
		for _, a := range x.Attempts {
			if a.Usage.Billing == nil {
				t.Fatalf("attempt %s lost its billing basis", a.ID)
			}
		}
	}
	// a restart keeps the unknown reserves and calls nothing
	rep2 := run(t, dir, b, plan, ps, w, o)
	if b.callCount() != 5 || rep2.Exposure.UnknownReservePico != 2*reserve {
		t.Fatalf("after restart: %d calls, %+v", b.callCount(), rep2.Exposure)
	}
}

func TestAPIJudgeAdmissionRefusalSendsNothing(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 1, haikuSettings)
	plan, ps := pricedPlan(t, w, p, table)
	reserve := reserveOf(t, p)
	b := newAPIJudge(p)
	// every answer is an HTTP error with unproven billing: the reserve of the first call stays held
	b.respond = func(string, int) runner.Completion {
		return apiFail(runner.CodeHTTPStatus, basis(runner.BillingUncertain, runner.EvidenceHTTPErrorUnproven))
	}
	f := anthropicFunding(t)
	o := apiOpts(t, haikuSettings, f, reserve+reserve/2, table) // room for one reserve, never two
	o.Concurrency = 1
	dir := t.TempDir()
	if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
		t.Fatal(err)
	}
	rep := run(t, dir, b, plan, ps, w, o)
	if b.callCount() != 1 {
		t.Fatalf("%d calls with room for one reserve (admission refusal must send nothing)", b.callCount())
	}
	if rep.Calls != 1 || rep.BudgetBlocked != 4 || rep.Failed != 1 || rep.Exposure.UnknownReservePico != reserve || rep.Exposure.Total() != reserve {
		t.Fatalf("report %+v exposure %+v", rep, rep.Exposure)
	}
}

func TestPrimaryRefusalNotVerdictNo(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 1, haikuSettings)
	plan, ps := pricedPlan(t, w, p, table)
	for name, c := range map[string]runner.Completion{
		"early free": apiRefusalFree(),
		"billed":     apiFail(runner.CodeRefusal, basis(runner.BillingChargeable, runner.EvidenceRefusalEarlyBilled)),
		"uncertain":  apiFail(runner.CodeRefusal, basis(runner.BillingUncertain, runner.EvidenceRefusalUnknownCategory)),
	} {
		b := newAPIJudge(p)
		c := c
		b.respond = func(string, int) runner.Completion { return c }
		o := apiOpts(t, haikuSettings, anthropicFunding(t), 20*usd, table)
		dir := t.TempDir()
		if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
			t.Fatal(err)
		}
		rep := run(t, dir, b, plan, ps, w, o)
		if rep.No != 0 || rep.Yes != 0 || rep.Failed != 5 || b.callCount() != 5 {
			t.Fatalf("%s: report %+v after %d calls", name, rep, b.callCount())
		}
		outs, _ := judge.Outcomes(dir, plan)
		for _, x := range outs {
			if x.State != judge.StateFailed || x.Reason != ident.Code(runner.CodeRefusal) || len(x.Attempts) != 1 {
				t.Fatalf("%s: a refusal became %+v", name, x)
			}
		}
	}
}

// ---- Sonnet reference ----

func TestSonnetReferenceSeparateResult(t *testing.T) {
	hp, sp := haikuProfile(), sonnetProfile()
	table := priceTable(t, hp, sp)
	f := anthropicFunding(t)

	// primary: Haiku refuses everything
	w := apiWorld(t, 1, haikuSettings)
	plan, ps := pricedPlan(t, w, hp, table)
	prim := newAPIJudge(hp)
	prim.respond = func(string, int) runner.Completion { return apiRefusalFree() }
	po := apiOpts(t, haikuSettings, f, 20*usd, table)
	dir := t.TempDir()
	if err := judge.Register(dir, prim, plan, ps, w.sel, po); err != nil {
		t.Fatal(err)
	}
	prep := run(t, dir, prim, plan, ps, w, po)
	if prep.Failed != 5 || prep.No != 0 {
		t.Fatalf("primary %+v", prep)
	}

	// reference: Sonnet answers yes, in its own plan, scope, stage and sub-cap
	ws := apiWorld(t, 1, sonnetSettings)
	rplan, rps, err := judge.BuildReferencePlan(ws.g, ws.qs, ws.sel, ws.ap, ws.id, key)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := judge.BindPricing(sp, table)
	if err != nil {
		t.Fatal(err)
	}
	rplan = rplan.WithPricing(rb)
	if rplan.BudgetScope != judge.ReferenceScope || rplan.BudgetScope == plan.BudgetScope || rplan.Judge.ID() == plan.Judge.ID() {
		t.Fatalf("the reference is not separate: %s %s", rplan.BudgetScope, rplan.Judge.ID())
	}
	ref := newAPIJudge(sp)
	ref.respond = func(string, int) runner.Completion { return apiOK("yes") }
	ro := apiOpts(t, sonnetSettings, f, 30*usd, table)
	if err := judge.Register(dir, ref, rplan, rps, ws.sel, ro); err != nil {
		t.Fatalf("Register reference: %v", err)
	}
	rrep, err := judge.Run(context.Background(), dir, ref, rplan, rps, ws.sel, ro)
	if err != nil {
		t.Fatal(err)
	}
	if rrep.Yes != 5 || rrep.Calls != 5 || rrep.CallsCap != judge.ReferenceCallsCap {
		t.Fatalf("reference %+v", rrep)
	}
	// the primary result is untouched by the reference: still five refusals, no fallback, own counters
	again, err := judge.Status(dir, plan)
	if err != nil || again.Failed != 5 || again.Yes != 0 || again.Calls != 5 || again.CallsCap != 705 {
		t.Fatalf("primary after reference: %+v %v", again, err)
	}
	pouts, _ := judge.Outcomes(dir, plan)
	routs, _ := judge.Outcomes(dir, rplan)
	for i := range pouts {
		if pouts[i].State != judge.StateFailed || routs[i].State != judge.StateYes || pouts[i].JudgeID == routs[i].JudgeID {
			t.Fatalf("task %d: primary %v, reference %v", i, pouts[i].State, routs[i].State)
		}
	}
	if prim.callCount() != 5 || ref.callCount() != 5 {
		t.Fatalf("primary %d calls, reference %d: no fallback, no cross-calls", prim.callCount(), ref.callCount())
	}
	// two allocations, one per stage, both in the anthropic ledger
	raw, _ := os.ReadFile(f.LedgerPath)
	if strings.Count(string(raw), `"kind":"allocation"`) != 2 || !strings.Contains(string(raw), `"stage":"judge-reference"`) || !strings.Contains(string(raw), `"stage":"judge"`) {
		t.Fatalf("ledger: %s", raw)
	}
	// the primary plan cannot run on the reference backend, nor the reference plan on the primary's
	if _, err := judge.Run(context.Background(), dir, ref, plan, ps, w.sel, po); err == nil {
		t.Fatal("the reference backend ran the primary plan")
	}
	// a primary judge never inherits the reference verdicts, and the reference is no label
	if rplan.O2.SampleID != "" {
		t.Fatal("a reference plan carries an O2 sample")
	}
}

// ---- no O2 transfer, blind export ----

func TestNoO2Transfer(t *testing.T) {
	// the CLI judge ran and produced verdicts for the sealed sample
	wc := newWorld(t, 3)
	cplan, cps := wc.build(t)
	cplan, err := judge.SelectO2(cplan, wc.meta(cplan), judge.O2Policy{N: 6}, key)
	if err != nil {
		t.Fatal(err)
	}
	cli := newFakeJudge()
	co := opts(t)
	cdir := t.TempDir()
	if err := judge.Register(cdir, cli, cplan, cps, wc.sel, co); err != nil {
		t.Fatal(err)
	}
	run(t, cdir, cli, cplan, cps, wc, co)
	cliOuts, _ := judge.Outcomes(cdir, cplan)

	// the API judge over the same answers: a new plan, its tasks unrun even in the CLI's run.db
	wa := apiWorld(t, 3, haikuSettings)
	aplan, _ := wa.build(t)
	aplan, err = judge.SelectO2(aplan, wa.meta(aplan), judge.O2Policy{N: 6}, key)
	if err != nil {
		t.Fatal(err)
	}
	aouts, err := judge.Outcomes(cdir, aplan)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range aouts {
		if o.State != judge.StateUnrun || len(o.Attempts) != 0 {
			t.Fatalf("CLI verdict leaked into the API judge: %+v", o)
		}
	}
	// the CLI outcomes cannot calibrate the API judge
	_, err = judge.Calibrate(judge.CalibrationInput{Plan: aplan, Sample: aplan.O2, Outcomes: cliOuts, Meta: wa.meta(aplan)})
	if ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("CLI outcomes calibrated the API judge: %v", err)
	}
	// and the CLI scope cannot be turned into a metered one by registering the API plan beside it
	p := haikuProfile()
	table := priceTable(t, p)
	pplan, pps := pricedPlan(t, wa, p, table)
	o := apiOpts(t, haikuSettings, anthropicFunding(t), 10*usd, table)
	if err := judge.Register(cdir, newAPIJudge(p), pplan, pps, wa.sel, o); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("API judge registered over the CLI scope: %v", err)
	}
}

func TestBlindExportNoBackendModelArm(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 6, haikuSettings)
	plan, ps := pricedPlan(t, w, p, table)
	// what a judge receives is the rendered input; what the owner receives is the packet file
	var seen []string
	for _, pk := range ps {
		b, _ := json.Marshal(pk)
		in, err := judge.RenderInput(pk)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, strings.ToLower(string(b)), strings.ToLower(in))
	}
	b := newAPIJudge(p)
	b.respond = func(string, int) runner.Completion { return apiOK("yes") }
	o := apiOpts(t, haikuSettings, anthropicFunding(t), 20*usd, table)
	dir := t.TempDir()
	if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
		t.Fatal(err)
	}
	run(t, dir, b, plan, ps, w, o)
	b.mu.Lock()
	for _, in := range b.inputs {
		seen = append(seen, strings.ToLower(in))
	}
	b.mu.Unlock()
	leaks := []string{"anthropic", "claude", "haiku", "sonnet", "opus", "api.anthropic.com", "minerva_anthropic", "adaptive", "effort", "price-table", "reserve",
		"memory-terra", "memory-luna", "hybrid", "raw/", "terra", "luna", "extractor", "arm", "cell", "backend", "model", "profile"}
	for _, s := range seen {
		for _, leak := range leaks {
			// "arm" and "cell" are whole words: the fixture questions are ordinary text
			hit := strings.Contains(s, leak)
			if leak == "arm" || leak == "cell" {
				hit = hasWord(s, leak)
			}
			if hit {
				t.Errorf("judge-visible text leaks %q: %.200s", leak, s)
			}
		}
	}
}

func hasWord(s, w string) bool {
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return !(r >= 'a' && r <= 'z') }) {
		if f == w {
			return true
		}
	}
	return false
}

func TestRunSyntheticRefusesAnUnmeteredAPIBackend(t *testing.T) {
	b := newAPIJudge(haikuProfile())
	if _, err := judge.RunSynthetic(context.Background(), b); ident.CodeOf(err) != ident.CodeBudget || b.callCount() != 0 {
		t.Fatalf("an API backend ran outside admission: %v (%d calls)", err, b.callCount())
	}
}
