package owneringest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/extractcfg"
	"aluna/minerva/extraction"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

type fixture struct {
	dir, planDir, runDir, ledger, price string
	p                                   *plan
	be                                  *countingBackend
}
type countingBackend struct {
	profile runner.Profile
	calls   atomic.Int64
	unknown bool
	cancel  bool
	entered chan struct{}
}

func (b *countingBackend) Profile() runner.Profile { return b.profile }
func (b *countingBackend) Generate(ctx context.Context, _ runner.Request) runner.Completion {
	n := b.calls.Add(1)
	if b.cancel {
		b.entered <- struct{}{}
		<-ctx.Done()
	}
	if b.cancel || (b.unknown && n == 1) {
		one := int64(1)
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{ProviderRequests: &one, Cost: runner.Cost{Source: runner.CostUnknown}}}
	}
	in, out, zero, one := int64(100), int64(20), int64(0), int64(1)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"schema_version":"extraction-output/1","items":[]}`), Usage: runner.Usage{ProviderRequests: &one, InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero, CacheWriteTokens: &zero, CacheWrite1hTokens: &zero, Cost: runner.Cost{Source: runner.CostUnknown}}}
}
func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func newFixture(t *testing.T) *fixture {
	t.Helper()
	x := &fixture{dir: t.TempDir()}
	x.planDir = filepath.Join(x.dir, "plan")
	x.runDir = filepath.Join(x.dir, "run")
	x.ledger = filepath.Join(x.dir, "lme.jsonl")
	x.price = filepath.Join(x.dir, "price.json")
	if err := os.Mkdir(x.planDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(x.ledger, nil, 0600); err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(x.dir, "export")
	if err := os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	var conversations []json.RawMessage
	for i := 0; i < 20; i++ {
		conversations = append(conversations, json.RawMessage(fmt.Sprintf(`{"conversation_id":"synthetic-%02d","current_node":"n","mapping":{"n":{"id":"n","message":{"id":"m","author":{"role":"user"},"create_time":1000,"content":{"content_type":"text","parts":["Synthetic fact."]}},"parent":null,"children":[]}}}`, i)))
	}
	writeJSON(t, filepath.Join(export, "conversations.json"), conversations)
	data := filepath.Join(x.dir, "store")
	svc, err := minerva.Open(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ImportPath(context.Background(), auth, "chatgpt", "chatgpt-web", "owner", export); err != nil {
		t.Fatal(err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	rp := filepath.Join(x.planDir, "runner.json")
	rawProfile := []byte(`{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"gpt-6-luna","model_revision":"synthetic","reasoning_effort":"high","max_output_tokens":16000,"schema_mode":"native","api_key_env":"TEST_MUST_NOT_READ_KEY"}`)
	t.Setenv("TEST_MUST_NOT_READ_KEY", "")
	if err = os.WriteFile(rp, rawProfile, 0600); err != nil {
		t.Fatal(err)
	}
	settings, err := runnerconfig.Parse(rawProfile)
	if err != nil {
		t.Fatal(err)
	}
	be, err := runnerconfig.New(settings, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "fake", true }})
	if err != nil {
		t.Fatal(err)
	}
	x.be = &countingBackend{profile: be.Profile()}
	rawPrice := []byte(fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":100000000000,"output":500000000000,"cache_read":10000000000,"cache_write":125000000000},"reserve":{"pico_per_call":16704000000,"applies_when":{"max_input_bytes":69632,"max_output_tokens":16000}}}]}`, model.RunnerProfileDigest(be.Profile())))
	if err = os.WriteFile(x.price, rawPrice, 0600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(x.planDir, "extract-config.json")
	instructions := filepath.Join(x.planDir, "instructions.txt")
	schema := filepath.Join(x.planDir, "schema.json")
	if err = os.WriteFile(instructions, []byte("Extract synthetic facts."), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(schema, extraction.OutputSchema(), 0600); err != nil {
		t.Fatal(err)
	}
	// The same native binding/config/source-manifest APIs as offline owner-plan.
	p0 := &plan{manifest: manifest{Store: data}}
	st, err := p0.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	binding, err := st.PutTimeBinding(context.Background(), auth, "owner", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "chatgpt-web", ScopeKind: "corpus", ScopeID: "owner-chatgpt", Zone: "Europe/Moscow"})
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(t, cfgPath, map[string]any{"version": "extract-config/1", "runner_config": rp, "prompt_file": instructions, "schema_file": schema, "segment_bytes": 16000, "source_namespace": "owner-chatgpt", "time_zone": "Europe/Moscow", "time_binding_sha256": binding, "limits": runner.Limits{MaxInputBytes: 24576, MaxOutputBytes: 1 << 20, MaxOutputTokens: 16000}, "budget": map[string]any{"mode": "metered", "max_calls_per_work": 2}})
	cfgRaw, _ := os.ReadFile(cfgPath)
	parsed, err := extractcfg.Parse(cfgRaw, extractcfg.Env{ReadFile: os.ReadFile, Profile: func(string) (runner.Profile, error) { return be.Profile(), nil }})
	if err != nil {
		t.Fatal(err)
	}
	prices, err := readPriceForTest(rawPrice)
	if err != nil {
		t.Fatal(err)
	}
	m := manifest{Version: "owner-ingest-plan/1", Store: data, ConfigID: parsed.Config.ID(), ProfileID: model.RunnerProfileDigest(be.Profile()), PriceID: prices, Binding: binding, Windows: 20, Pins: map[string]string{"runner_config": string(ident.HashBytes(rawProfile)), "price_table": string(ident.HashBytes(rawPrice))}}
	probes, _, err := st.ListConversationProbes(context.Background(), auth, "owner", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	var scope []string
	for _, probe := range probes {
		o, err := st.ReadObservation(context.Background(), auth, "owner", probe.ConversationID)
		if err != nil {
			t.Fatal(err)
		}
		m.Conversations = append(m.Conversations, struct {
			ID        string `json:"id"`
			SourceSHA string `json:"source_sha256"`
			Windows   int    `json:"windows"`
		}{probe.ConversationID, o.Manifest.SourceDigest, 1})
		if len(scope) < 16 {
			scope = append(scope, probe.ConversationID)
		}
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(x.planDir, "PLAN.json"), m)
	if err = os.WriteFile(filepath.Join(x.planDir, "sol-owner-pilot-scope.txt"), []byte(strings.Join(scope, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	x.p, err = load(x.planDir, x.runDir, x.ledger, x.price)
	if err != nil {
		t.Fatal(err)
	}
	return x
}
func (x *fixture) run(t *testing.T, phase string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := execute(context.Background(), []string{"--plan-dir", x.planDir, "--run-dir", x.runDir, "--lme-ledger", x.ledger, "--price-table", x.price, "--phase", phase, "--allow-hosted"}, &out, x.be)
	return out.String(), err
}
func lines(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var v map[string]any
		if json.Unmarshal([]byte(line), &v) != nil {
			t.Fatal("invalid ledger")
		}
		out = append(out, v)
	}
	return out
}

func TestPilotFullReplaySettlesOneLedgerExactlyOnce(t *testing.T) {
	x := newFixture(t)
	dbBefore, err := os.ReadFile(filepath.Join(x.p.Store, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.run(t, "prepare"); err != nil {
		t.Fatal(err)
	}
	if x.be.calls.Load() != 0 || len(lines(t, x.ledger)) != 0 {
		t.Fatal("prepare spent")
	}
	dbAfter, err := os.ReadFile(filepath.Join(x.p.Store, "minerva.db"))
	if err != nil || !bytes.Equal(dbBefore, dbAfter) {
		t.Fatal("prepare mutated store")
	}

	if _, err := os.Stat(x.runDir); !os.IsNotExist(err) {
		t.Fatal("prepare created run directory")
	}
	for _, phase := range []string{"pilot", "pilot", "full", "full"} {
		if _, err := x.run(t, phase); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
	}
	if x.be.calls.Load() != 20 || len(lines(t, x.ledger)) != 1 {
		t.Fatalf("replayed calls=%d ledger=%v", x.be.calls.Load(), lines(t, x.ledger))
	}
	first, err := x.run(t, "settle")
	if err != nil {
		t.Fatal(err)
	}
	second, err := x.run(t, "settle")
	if err != nil || first != second {
		t.Fatal("settlement not replayed")
	}
	var s settlement
	if json.Unmarshal([]byte(first), &s) != nil || s.Result.SettledPico != 400_000_000 || s.Result.UnknownReservePico != 0 || s.Result.OpenReservePico != 0 || s.Result.ReleasedPico != stageCap-s.Result.Total() {
		t.Fatalf("exposure %s", first)
	}
	if len(lines(t, x.ledger)) != 2 {
		t.Fatal("aggregate duplicated")
	}
	if _, err = x.run(t, "full"); err == nil || x.be.calls.Load() != 20 {
		t.Fatal("closed allocation dispatched")
	}
	if err = os.Remove(filepath.Join(x.runDir, "SETTLEMENT.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = x.run(t, "full"); err == nil || x.be.calls.Load() != 20 {
		t.Fatal("aggregate closure alone did not block dispatch")
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(x.p.Store, "minerva.db")+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for table, want := range map[string]int{"extraction_ledgers": 1, "extraction_attempts": 20} {
		var n int
		if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != want {
			t.Fatalf("%s=%d %v", table, n, err)
		}
	}
	runDB, err := sql.Open("sqlite", "file:"+filepath.Join(x.runDir, "run.db")+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer runDB.Close()
	var n int
	if err = runDB.QueryRow("SELECT count(*) FROM attempt").Scan(&n); err != nil || n != 0 {
		t.Fatal("duplicated per-attempt accounting")
	}
}

func TestAggregateCapAndIdentityDriftRefuseBeforeCalls(t *testing.T) {
	t.Run("cap", func(t *testing.T) {
		x := newFixture(t)
		a := rundb.Allocation{Scope: "previous", Stage: "other", CapPico: 56_000_000_000_000, CallsCap: 1, Funding: x.p.funding, Binding: rundb.ExecBinding{CanonicalRoot: x.dir, RunDBID: "other.db", InstanceID: "other", ParentPlanID: ident.HashBytes([]byte("previous"))}}
		if _, err := rundb.SealAllocation(a, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := x.run(t, "pilot"); err == nil || x.be.calls.Load() != 0 || len(lines(t, x.ledger)) != 1 {
			t.Fatal("cap overrun")
		}
	})
	t.Run("drift", func(t *testing.T) {
		x := newFixture(t)
		if _, err := x.run(t, "pilot"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(x.planDir, "sol-owner-pilot-scope.txt")
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString("\n")
		f.Close()
		if _, err = x.run(t, "pilot"); err == nil || x.be.calls.Load() != 16 || len(lines(t, x.ledger)) != 1 {
			t.Fatal("identity drift allocated/spent")
		}
	})
}

func TestUnknownReserveAndLostSettlementReplyArePreserved(t *testing.T) {
	x := newFixture(t)
	x.be.unknown = true
	if _, err := x.run(t, "pilot"); err == nil {
		t.Fatal("unknown pilot should report holes")
	}
	if _, err := x.run(t, "pilot"); err == nil || x.be.calls.Load() != 16 {
		t.Fatal("unknown resent")
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(x.ledger, 0400); err != nil {
			t.Fatal(err)
		}
		if _, err := x.p.settle(context.Background()); err == nil {
			t.Fatal("expected aggregate write failure")
		}
		if _, err := os.Stat(filepath.Join(x.runDir, "SETTLEMENT.json")); err != nil {
			t.Fatal("snapshot not saved before aggregate write")
		}
		if _, err := x.run(t, "pilot"); err == nil || x.be.calls.Load() != 16 {
			t.Fatal("pending settlement allowed paid work")
		}
		if err := os.Chmod(x.ledger, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := x.p.settle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Result.UnknownReservePico != 16_704_000_000 || s.Result.OpenReservePico != 0 || s.Result.SettledPico != 300_000_000 {
		t.Fatalf("unknown exposure %+v", s)
	}
	ledgerBefore, _ := os.ReadFile(x.ledger)
	// Repeat after a successful aggregate append whose acknowledgement was lost:
	// the exact saved snapshot is reused without a new aggregate line.
	again, err := x.p.settle(context.Background())
	if err != nil || again != s {
		t.Fatalf("settlement replay %v", err)
	}
	ledgerAfter, _ := os.ReadFile(x.ledger)
	if !bytes.Equal(ledgerBefore, ledgerAfter) {
		t.Fatal("second settlement line")
	}
}

func TestCancelRestartRetainsUnknownsAndFinishesUnstarted(t *testing.T) {
	x := newFixture(t)
	x.be.cancel = true
	x.be.entered = make(chan struct{}, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := x.p.drive(ctx, "pilot", x.be); done <- err }()
	for i := 0; i < 16; i++ {
		select {
		case <-x.be.entered:
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("calls did not start")
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not join")
	}
	x.be.cancel = false
	if _, err := x.run(t, "pilot"); err == nil || x.be.calls.Load() != 16 {
		t.Fatal("restart resent unknowns")
	}
	if _, err := x.run(t, "full"); err == nil || x.be.calls.Load() != 20 {
		t.Fatal("full did not preserve unknowns and finish remaining")
	}
	s, err := x.p.settle(context.Background())
	if err != nil || s.Result.UnknownReservePico != 16*16_704_000_000 || s.Result.OpenReservePico != 0 || s.Result.SettledPico != 80_000_000 {
		t.Fatalf("cancel/restart money %+v %v", s, err)
	}
}

func TestHelpFlagsAndHostedOptInAreSafe(t *testing.T) {
	for _, help := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := execute(context.Background(), []string{help}, &out, nil); err != nil || !strings.Contains(out.String(), "one allocation $5") {
			t.Fatalf("help %v", err)
		}
	}
	x := newFixture(t)
	var out bytes.Buffer
	args := []string{"--plan-dir", x.planDir, "--run-dir", x.runDir, "--lme-ledger", x.ledger, "--price-table", x.price, "--phase", "pilot"}
	if err := execute(context.Background(), args, &out, x.be); !errors.Is(err, model.ErrDenied) || x.be.calls.Load() != 0 || len(lines(t, x.ledger)) != 0 {
		t.Fatal("missing opt-in spent")
	}
	if err := execute(context.Background(), []string{"--SECRET_FLAG"}, &out, nil); err == nil || strings.Contains(err.Error(), "SECRET_FLAG") {
		t.Fatal("unsafe flag error")
	}
}

func readPriceForTest(b []byte) (string, error) {
	p, err := pricetable.Parse(b)
	if err != nil {
		return "", err
	}
	return p.PriceTableID(), nil
}

func TestMissingProductLedgerCannotReleaseFundedMoney(t *testing.T) {
	x := newFixture(t)
	path := filepath.Join(x.p.Store, "minerva.db")
	pristine, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = x.run(t, "pilot"); err != nil {
		t.Fatal(err)
	}
	// A store restored independently of its aggregate ledger has lost accounting.
	// Treat this as unresolved exposure; never settle the allocation as free.
	if err = os.WriteFile(path, pristine, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = x.p.settle(context.Background()); err == nil {
		t.Fatal("missing accounting was settled as zero")
	}
	if len(lines(t, x.ledger)) != 1 {
		t.Fatal("funded money released after lost accounting")
	}
}
