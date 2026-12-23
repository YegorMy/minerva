package owneringest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/extractcfg"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

type fixture struct {
	dir, planDir, runDir, price string
	p                           *plan
	be                          *countingBackend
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
	x.price = filepath.Join(x.dir, "price.json")
	if err := os.Mkdir(x.planDir, 0700); err != nil {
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
	x.p, err = load(x.planDir, x.runDir, x.price)
	if err != nil {
		t.Fatal(err)
	}
	return x
}
func (x *fixture) run(t *testing.T, phase string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := execute(context.Background(), []string{"--plan-dir", x.planDir, "--run-dir", x.runDir, "--price-table", x.price, "--phase", phase, "--allow-hosted"}, &out, x.be)
	return out.String(), err
}

func TestPilotFullReplayAccountsInOneNativeLedger(t *testing.T) {
	x := newFixture(t)
	dbBefore, err := os.ReadFile(filepath.Join(x.p.Store, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.run(t, "prepare"); err != nil {
		t.Fatal(err)
	}
	if x.be.calls.Load() != 0 {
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
	if x.be.calls.Load() != 20 {
		t.Fatalf("replayed calls=%d", x.be.calls.Load())
	}
	s := nativeExposure(t, x)
	if s.SettledPico != 400_000_000 || s.UnknownReservePico != 0 || s.OpenReservePico != 0 {
		t.Fatalf("exposure %+v", s)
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
	if _, err = os.Stat(filepath.Join(x.runDir, "run.db")); !os.IsNotExist(err) {
		t.Fatal("created duplicate accounting database", err)
	}
}

func TestPlanIdentityDriftRefusesBeforeCalls(t *testing.T) {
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
		if _, err = x.run(t, "pilot"); err == nil || x.be.calls.Load() != 16 {
			t.Fatal("identity drift allocated/spent")
		}
	})
}

func TestUnknownReserveSurvivesReplay(t *testing.T) {
	x := newFixture(t)
	x.be.unknown = true
	if _, err := x.run(t, "pilot"); err == nil {
		t.Fatal("unknown pilot should report holes")
	}
	if _, err := x.run(t, "pilot"); err == nil || x.be.calls.Load() != 16 {
		t.Fatal("unknown resent")
	}
	s := nativeExposure(t, x)
	if s.UnknownReservePico != 16_704_000_000 || s.OpenReservePico != 0 || s.SettledPico != 300_000_000 {
		t.Fatalf("unknown exposure %+v", s)
	}
	if again := nativeExposure(t, x); again != s {
		t.Fatal("reading accounting changed money")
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
	s := nativeExposure(t, x)
	if s.UnknownReservePico != 16*16_704_000_000 || s.OpenReservePico != 0 || s.SettledPico != 80_000_000 {
		t.Fatalf("cancel/restart money %+v", s)
	}

}

func TestHelpFlagsAndHostedOptInAreSafe(t *testing.T) {
	for _, help := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := execute(context.Background(), []string{help}, &out, nil); err != nil || !strings.Contains(out.String(), "one native ledger capped at $5") {
			t.Fatalf("help %v", err)
		}
	}
	x := newFixture(t)
	var out bytes.Buffer
	args := []string{"--plan-dir", x.planDir, "--run-dir", x.runDir, "--price-table", x.price, "--phase", "pilot"}
	if err := execute(context.Background(), args, &out, x.be); !errors.Is(err, model.ErrDenied) || x.be.calls.Load() != 0 {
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

func nativeExposure(t *testing.T, x *fixture) rundb.Exposure {
	t.Helper()
	ro, e := sqlite.OpenReadOnly(context.Background(), x.p.Store, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ro.Close()
	v, e := ro.LedgerTotalsInSpace(context.Background(), auth, "owner", x.p.scope())
	if e != nil {
		t.Fatal(e)
	}
	return rundb.Exposure{SettledPico: v.MeteredPicoUSD, UnknownReservePico: v.UnknownReservedPico, OpenReservePico: v.OpenReservedPico}
}

func TestRetiredBridgeRefusesBeforeNativeStoreWrites(t *testing.T) {
	x := newFixture(t)
	if e := os.MkdirAll(x.runDir, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(x.runDir, "ALLOCATION.json"), []byte(`{}`), 0600); e != nil {
		t.Fatal(e)
	}
	dbPath := filepath.Join(x.p.Store, "minerva.db")
	before, e := os.ReadFile(dbPath)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = x.run(t, "pilot"); e == nil || !strings.Contains(e.Error(), "financial protocol") {
		t.Fatalf("retired run: %v", e)
	}
	after, e := os.ReadFile(dbPath)
	if e != nil || !bytes.Equal(before, after) || x.be.calls.Load() != 0 {
		t.Fatal("archive changed native store")
	}
	if _, e = os.Stat(filepath.Join(x.runDir, "PLAN-ID.json")); !os.IsNotExist(e) {
		t.Fatal("retired run wrote new identity")
	}
	for _, args := range [][]string{{"--lme-ledger", "retired"}, {"--phase", "settle"}} {
		if e := execute(context.Background(), args, io.Discard, x.be); e == nil {
			t.Fatal("retired arguments accepted")
		}
	}
}
