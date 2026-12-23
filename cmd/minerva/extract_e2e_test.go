package main

// P2.4a fake end-to-end (C02-C08): the real CLI path (executeWith -> Driver -> Executor ->
// ApplyGuarded) over a real SQLite store in a temp dir and a deterministic counting fake
// Generator. Synthetic data only; no network, no real backend.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/runner"
)

type e2eGen struct {
	mu    sync.Mutex
	calls int
	// hook decides the result of call n (1-based); nil: a good output with unknown cost.
	hook func(n int, req runner.Request) runner.Result
}

func (g *e2eGen) Profile() runner.Profile { return cliProfile }
func (g *e2eGen) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	g.mu.Lock()
	g.calls++
	n := g.calls
	g.mu.Unlock()
	if g.hook != nil {
		if r := g.hook(n, req); r.Status != "" {
			r.TaskID, r.AttemptID = req.TaskID, req.AttemptID
			return r, nil
		}
	}
	return e2eOK(req, runner.Cost{Source: runner.CostUnknown}), nil
}
func (g *e2eGen) count() int { g.mu.Lock(); defer g.mu.Unlock(); return g.calls }

func e2eOK(req runner.Request, cost runner.Cost) runner.Result {
	var w model.WireConversation
	if err := json.Unmarshal([]byte(req.Input), &w); err != nil || len(w.Events) == 0 {
		panic("fake generator: input is not a wire conversation")
	}
	ev := w.Events[0]
	quote := ev.Text[:strings.Index(ev.Text, ".")+1]
	items := []extraction.ExtractionItem{{LocalID: "i1", Statement: "stmt i1", Basis: "reported", RecordKind: model.RecordFact, Actor: "user",
		Scope: extraction.ItemScope{Kind: "unknown"}, OccurredAt: extraction.ItemTime{Kind: extraction.TimeUnknown}, ValidFrom: extraction.ItemTime{Kind: extraction.TimeUnknown},
		Evidence: []extraction.ItemEvidence{{Alias: ev.EventID, Quote: quote}}}}
	b, _ := json.Marshal(extraction.ExtractionOutput{SchemaVersion: extraction.OutputSchemaVersion, Items: items})
	one, in, out := int64(1), int64(100), int64(20)
	return runner.Result{Status: runner.StatusOK, Payload: b, Usage: runner.Usage{AdapterAttempts: 1, ProviderRequests: &one, InputTokens: &in, OutputTokens: &out, Cost: cost}}
}

type e2e struct {
	t                           *testing.T
	dir, data, cfg, metCfg, scp string
	price                       string
	gen                         *e2eGen
	deps                        extractDeps
	bindingSHA                  string
}

func sha256hex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func newE2E(t *testing.T, sourceTime ...time.Time) *e2e {
	t.Helper()
	x := &e2e{t: t, dir: t.TempDir(), gen: &e2eGen{}}
	x.data = filepath.Join(x.dir, "data")
	ctx := context.Background()
	b, err := blobfs.New(filepath.Join(x.data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, x.data, b)
	if err != nil {
		t.Fatal(err)
	}
	owner := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	t1 := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	if len(sourceTime) != 0 {
		t1 = sourceTime[0]
	}
	var evs []model.Event
	for i := 1; i <= 4; i++ {
		parent := ""
		if i > 1 {
			parent = fmt.Sprintf("a/e%d", i-1)
		}
		text := fmt.Sprintf("Fact %d says Mia is cat %d. %s", i, i, strings.Repeat("pad ", 70))
		evs = append(evs, model.Event{ID: fmt.Sprintf("a/e%d", i), ConversationID: "c1", ExternalID: fmt.Sprintf("x-e%d", i), ParentID: parent, Role: "user", Kind: "text",
			Ordinal: int64(i), OccurredAt: &t1, Raw: []byte(`{}`), Locator: fmt.Sprintf("l:e%d", i), ArtifactID: "art1", Parts: []model.Part{{Kind: "text", Text: text}}})
	}
	art := app.Artifact{ID: "art1", SpaceID: "a", Digest: sha256hex("d-art1"), Blob: sha256hex("s-a") + "/" + sha256hex("b-art1")}
	run, err := st.BeginImport(ctx, owner, "a", "chatgpt", "o1", "fp-art1", []app.Artifact{art})
	if err != nil {
		t.Fatal(err)
	}
	batch := app.Batch{Conversations: []model.Conversation{{ID: "c1", SpaceID: "a", Provider: "chatgpt", Origin: "o1", ExternalID: "x-c1", Title: "t", ActiveLeafEventID: "a/e4"}}, Events: evs}
	if _, err := st.CommitBatch(ctx, owner, run, "a", batch); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishImport(ctx, owner, run, "a", "completed", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutTimeBinding(ctx, owner, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}); err != nil {
		t.Fatal(err)
	}
	obs, err := st.ReadObservation(ctx, owner, "a", "c1")
	if err != nil || obs.Status != model.ReadOK {
		t.Fatalf("observation: %v %v", obs.Status, err)
	}
	x.bindingSHA = obs.Manifest.TimeBindingSHA256
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(x.dir, "prompt.txt"), "Extract beliefs from the conversation window.")
	writeFile(t, filepath.Join(x.dir, "schema.json"), string(extraction.OutputSchema()))
	writeFile(t, filepath.Join(x.dir, "runner.json"), `{}`)
	cfg := func(mode string) string {
		return `{"version":"extract-config/1","runner_config":"runner.json","prompt_file":"prompt.txt","schema_file":"schema.json","segment_bytes":700,"source_namespace":"e2e",` +
			`"time_zone":"Europe/Moscow","time_binding_sha256":"` + x.bindingSHA + `","limits":{"max_input_bytes":8000,"max_output_bytes":8000,"max_output_tokens":1000},` +
			`"budget":{"mode":"` + mode + `","max_calls_per_work":2},"freeze":{"data_sha256":"declared-only"}}`
	}
	x.cfg = writeFile(t, filepath.Join(x.dir, "sub.json"), cfg("subscription"))
	x.metCfg = writeFile(t, filepath.Join(x.dir, "met.json"), cfg("metered"))
	x.scp = writeFile(t, filepath.Join(x.dir, "scope.txt"), "c1\n")
	x.price = writeFile(t, filepath.Join(x.dir, "price.json"), fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"reported_usd",`+
		`"reserve":{"pico_per_call":9000,"applies_when":{"max_input_bytes":8000,"max_output_tokens":1000}}}]}`, model.RunnerProfileDigest(cliProfile)))
	x.deps = prodExtractDeps()
	x.deps.Generator = func(string, bool) (morpheus.Generator, error) { return x.gen, nil }
	x.deps.Now = func() time.Time { return time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC) }
	return x
}

func (x *e2e) do(args ...string) (string, error) {
	x.t.Helper()
	var out, errOut bytes.Buffer
	err := executeWith(append([]string{"--data", x.data}, args...), &out, &errOut, x.deps)
	return out.String(), err
}

func (x *e2e) run(extra ...string) (report.Report, error) {
	x.t.Helper()
	out, err := x.do(append([]string{"extract", "run", "--space", "a", "--scope-file", x.scp, "--config", x.cfg, "--ledger", "L-e2e", "--max-calls", "100"}, extra...)...)
	var rep report.Report
	if strings.Contains(out, `"error"`) && !strings.Contains(out, `"identities"`) {
		x.t.Logf("error body: %s (err=%v)", out, err)
		return rep, err
	}
	oneJSON(x.t, out, &rep)
	return rep, err
}

func fileSnapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			raw, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, p)
			fmt.Fprintf(&b, "%s %x\n", rel, sha256.Sum256(raw))
		}
		return nil
	})
	return b.String()
}

func TestE2ERunAppliesEveryWindowAndResumeNeverGeneratesAgain(t *testing.T) {
	x := newE2E(t)
	rep, err := x.run("--report", filepath.Join(x.dir, "r.json"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if x.gen.count() != 4 || len(rep.Windows) != 4 || rep.Status != "ok" || len(rep.Holes) != 0 {
		t.Fatalf("calls=%d windows=%d status=%s holes=%+v", x.gen.count(), len(rep.Windows), rep.Status, rep.Holes)
	}
	for _, w := range rep.Windows {
		if w.Class != "mapped" || w.Install != "active" || w.UnitsTotal < 1 || w.UnitsTotal != w.UnitsCommitted || w.ConversationID != "c1" || len(w.WindowKey) != 64 {
			t.Fatalf("window: %+v", w)
		}
	}
	c := rep.Counts
	if c.Items.Accepted != 4 || c.EvidenceOutcomes.Resolved != 4 || c.ValidFromPrecision["unknown"] != 4 || c.BodyUnavailable != 0 {
		t.Fatalf("counts: %+v", c)
	}
	if rep.Ledger.SubscriptionCalls != 4 || rep.Ledger.HeadroomCalls == nil || *rep.Ledger.HeadroomCalls != 96 || rep.Identities.LedgerID != "L-e2e" || rep.Identities.UserVersion < 9 {
		t.Fatalf("ledger/identities: %+v %+v", rep.Ledger, rep.Identities)
	}
	if string(rep.Identities.Freeze) != `{"data_sha256":"declared-only"}` {
		t.Fatalf("declared freeze not echoed: %s", rep.Identities.Freeze)
	}
	jobID := rep.Identities.JobID

	// C03: resume needs no config/runner/prompt/price file and makes 0 calls.
	for _, f := range []string{"prompt.txt", "schema.json", "runner.json", "sub.json", "met.json", "price.json"} {
		os.Remove(filepath.Join(x.dir, f))
	}
	out, err := x.do("extract", "resume", "--space", "a", "--job", jobID)
	if err != nil {
		t.Fatalf("resume: %v %s", err, out)
	}
	var again report.Report
	oneJSON(t, out, &again)
	if x.gen.count() != 4 || len(again.Windows) != 4 || again.Status != "ok" || again.Ledger.SubscriptionCalls != 4 {
		t.Fatalf("resume changed the outcome: calls=%d %+v", x.gen.count(), again.Ledger)
	}

	// C05: status is read-only: the store files are byte-identical before and after.
	before := fileSnapshot(t, x.data)
	s1, err := x.do("extract", "status", "--space", "a", "--job", jobID)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := x.do("extract", "status", "--space", "a", "--job", jobID)
	if fileSnapshot(t, x.data) != before {
		t.Fatal("status changed the store")
	}
	var st report.Report
	oneJSON(t, s1, &st)
	if s1 != s2 || st.Command != "status" || len(st.Windows) != 4 {
		t.Fatalf("status output unstable or wrong: %s", s1)
	}
	if strings.Contains(s1, "stmt i1") || strings.Contains(s1, "Mia is cat") {
		t.Fatal("status leaked statement or source text")
	}
}

func TestE2EUnknownOutcomeIsAHoleAndResumeDoesNotRetry(t *testing.T) {
	x := newE2E(t)
	x.gen.hook = func(n int, req runner.Request) runner.Result {
		if n == 3 {
			return runner.Result{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{AdapterAttempts: 1, Cost: runner.Cost{Source: runner.CostUnknown}}}
		}
		return runner.Result{}
	}
	rep, err := x.run()
	if codeOf(t, err) != 3 {
		t.Fatalf("holes must exit 3, got %v", err)
	}
	if x.gen.count() != 4 || rep.Status != "holes" || len(rep.Holes) != 1 || rep.Holes[0].Class != "unknown" {
		t.Fatalf("calls=%d %+v", x.gen.count(), rep.Holes)
	}
	if rep.Ledger.UnknownAttempts != 1 {
		t.Fatalf("unknown attempts: %+v", rep.Ledger)
	}
	jobID := rep.Identities.JobID
	out, err := x.do("extract", "resume", "--space", "a", "--job", jobID)
	if codeOf(t, err) != 3 || x.gen.count() != 4 {
		t.Fatalf("resume must not retry: %v calls=%d", err, x.gen.count())
	}
	var again report.Report
	oneJSON(t, out, &again)
	if len(again.Holes) != 1 || again.Ledger.UnknownAttempts != 1 {
		t.Fatalf("%+v", again)
	}
	// Re-running the same job loads it, does not dispatch the unknown window again.
	if _, err := x.run("--job", jobID); codeOf(t, err) != 3 || x.gen.count() != 4 {
		t.Fatalf("rerun: %v calls=%d", err, x.gen.count())
	}
}

func TestE2EInterruptThenResumeCompletesFromDurableStateOnly(t *testing.T) {
	x := newE2E(t)
	x.gen.hook = func(n int, req runner.Request) runner.Result {
		if n == 3 {
			syscall.Kill(os.Getpid(), syscall.SIGINT) // the real cancellation path of the CLI
			time.Sleep(200 * time.Millisecond)
		}
		return runner.Result{}
	}
	_, err := x.run()
	if err == nil || codeOf(t, err) == 0 {
		t.Fatalf("an interrupted run must fail: %v", err)
	}
	callsAfter := x.gen.count()
	if callsAfter > 3 {
		t.Fatalf("no window may be dispatched after the interrupt: %d", callsAfter)
	}
	jobID := onlyJobID(t, x.data)
	out, err := x.do("extract", "resume", "--space", "a", "--job", jobID)
	if x.gen.count() != callsAfter {
		t.Fatalf("resume generated: %d -> %d", callsAfter, x.gen.count())
	}
	var rep report.Report
	oneJSON(t, out, &rep)
	if codeOf(t, err) != 3 || rep.Status != "holes" || len(rep.Holes) == 0 {
		t.Fatalf("windows never dispatched stay holes under resume: %v %+v", err, rep.Holes)
	}
	applied := 0
	for _, w := range rep.Windows {
		if w.Install == "active" {
			applied++
		}
	}
	if applied < 2 {
		t.Fatalf("the windows finished before the interrupt must be applied: %d (%+v)", applied, rep.Windows)
	}
}

func onlyJobID(t *testing.T, data string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id string
	if err := db.QueryRow("SELECT id FROM extraction_jobs").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestE2EMeteredLedgerShowsKnownCostAndUnknownReserveTogether(t *testing.T) {
	x := newE2E(t)
	x.gen.hook = func(n int, req runner.Request) runner.Result {
		if n%2 == 1 {
			amt := "0.0000000005"
			return e2eOK(req, runner.Cost{Amount: &amt, Currency: "USD", Source: runner.CostReported})
		}
		return runner.Result{}
	}
	out, err := x.do("extract", "run", "--space", "a", "--scope-file", x.scp, "--config", x.metCfg, "--ledger", "L-met", "--price-table", x.price, "--max-usd", "1")
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var rep report.Report
	oneJSON(t, out, &rep)
	l := rep.Ledger
	if l.MeteredPico != 1000 || l.UnknownAttempts != 2 || l.UnknownReserve != 18000 || l.OpenReservePico != 0 {
		t.Fatalf("ledger: %+v", l)
	}
	if l.HeadroomPico == nil || *l.HeadroomPico != 1_000_000_000_000-1000-18000 || rep.Identities.PriceTableID == "" {
		t.Fatalf("headroom/price: %+v %s", l, rep.Identities.PriceTableID)
	}
}

func TestE2EUnreadableConversationIsAHoleEvenWithoutWork(t *testing.T) {
	x := newE2E(t)
	writeFile(t, x.scp, "c1\nghost\n")
	rep, err := x.run()
	if codeOf(t, err) != 3 || rep.Status != "holes" {
		t.Fatalf("%v %+v", err, rep.Status)
	}
	var found bool
	for _, h := range rep.Holes {
		if h.ConversationID == "ghost" && h.WorkKey == "" {
			found = true
		}
	}
	if !found || len(rep.Windows) != 4 {
		t.Fatalf("source-level hole missing: %+v", rep.Holes)
	}
}

func TestE2ERunRefusesPinMismatchOfAnExistingJob(t *testing.T) {
	x := newE2E(t)
	rep, err := x.run()
	if err != nil {
		t.Fatal(err)
	}
	jobID := rep.Identities.JobID
	calls := x.gen.count()
	// another ledger is not the job's pin
	out, err := x.do("extract", "run", "--space", "a", "--scope-file", x.scp, "--config", x.cfg, "--ledger", "OTHER", "--max-calls", "100", "--job", jobID)
	if codeOf(t, err) != 2 || x.gen.count() != calls {
		t.Fatalf("pin mismatch: %v %s", err, out)
	}
	// resume overrides are compared with the pins too
	out, err = x.do("extract", "resume", "--space", "a", "--job", jobID, "--config", x.cfg, "--ledger", "OTHER")
	if codeOf(t, err) != 2 {
		t.Fatalf("resume pin mismatch: %v %s", err, out)
	}
	// unknown job and wrong space are refusals, not crashes
	if _, err = x.do("extract", "status", "--space", "a", "--job", "nope"); codeOf(t, err) != 2 {
		t.Fatalf("unknown job: %v", err)
	}
	if _, err = x.do("extract", "status", "--space", "other", "--job", jobID); codeOf(t, err) != 2 {
		t.Fatalf("wrong space: %v", err)
	}
}
