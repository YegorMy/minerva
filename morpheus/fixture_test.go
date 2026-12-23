package morpheus

// Fixtures of the b2 vectors: the REAL sqlite Store over a t.TempDir() database, a fake
// deterministic Generator that counts calls, a fake price seam and a fault-injecting Store
// wrapper. Synthetic data only; no network, no real backend.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/storage"
)

var (
	owner = model.Auth{Principal: "owner", Owner: true}
	pa    = model.Auth{Principal: "pa", Spaces: []string{"a"}, Writable: true}
	pb    = model.Auth{Principal: "pb", Spaces: []string{"b"}, Writable: true}

	errCrash = errors.New("injected crash")
	errLost  = errors.New("injected lost reply")
)

const (
	segBytes = 700
	pastTS   = "2000-01-01T00:00:00.000000000Z"
	secret   = "SECRET-PAYLOAD-MARKER"
)

var _ Store = (*sqlite.Store)(nil)

func shaOf(b []byte) string  { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func hexSHA(s string) string { return shaOf([]byte(s)) }
func ptr[T any](v T) *T      { return &v }

// ------------------------------------------------------------------ fake generator

type fakeGen struct {
	mu      sync.Mutex
	profile runner.Profile
	calls   int
	reqs    []runner.Request
	build   func(req runner.Request) runner.Result
	onRun   func(ctx context.Context, req runner.Request)
}

func okUsage() runner.Usage {
	one := int64(1)
	return runner.Usage{AdapterAttempts: 1, ProviderRequests: &one, InputTokens: ptr(int64(100)), OutputTokens: ptr(int64(20)), Cost: runner.Cost{Source: runner.CostUnknown}}
}

func (g *fakeGen) Profile() runner.Profile { return g.profile }
func (g *fakeGen) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	g.mu.Lock()
	g.calls++
	cp := req
	cp.Schema = append([]byte(nil), req.Schema...)
	g.reqs = append(g.reqs, cp)
	hook, build := g.onRun, g.build
	g.mu.Unlock()
	if hook != nil {
		hook(ctx, req)
	}
	if build == nil {
		return resultOf(req, runner.StatusOK, outputFor(req, "good")), nil
	}
	return build(req), nil
}
func (g *fakeGen) count() int { g.mu.Lock(); defer g.mu.Unlock(); return g.calls }
func (g *fakeGen) req(i int) runner.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reqs[i]
}

func resultOf(req runner.Request, st runner.Status, payload []byte) runner.Result {
	r := runner.Result{TaskID: req.TaskID, AttemptID: req.AttemptID, Status: st, Usage: okUsage()}
	switch st {
	case runner.StatusOK:
		r.Payload = payload
	case runner.StatusFailed:
		r.ErrorCode = runner.CodeSchemaViolation
	case runner.StatusCancelled:
		r.ErrorCode = runner.CodeCancelled
	case runner.StatusUnknown:
		r.ErrorCode = runner.CodeUnknownOutcome
	}
	return r
}

// outputFor builds a schema-valid extraction output over the first wire event of req. Each kind
// is one item: "good" quotes the event, "bad" quotes text that is not in the source, "dup" is a
// "good" item that reuses local_id i1.
func outputFor(req runner.Request, kinds ...string) []byte {
	var w model.WireConversation
	if err := json.Unmarshal([]byte(req.Input), &w); err != nil || len(w.Events) == 0 {
		panic("fake generator: input is not a wire conversation")
	}
	ev := w.Events[0]
	quote := ev.Text[:strings.Index(ev.Text, ".")+1]
	items := []extraction.ExtractionItem{}
	for i, k := range kinds {
		id := fmt.Sprintf("i%d", i+1)
		q := quote
		if k == "bad" {
			q = "NOT-IN-THE-SOURCE"
		}
		if k == "dup" {
			id = "i1"
		}
		items = append(items, extraction.ExtractionItem{LocalID: id, Statement: "stmt " + id, Basis: "reported", RecordKind: model.RecordFact, Actor: "user",
			Scope: extraction.ItemScope{Kind: "unknown"}, OccurredAt: extraction.ItemTime{Kind: extraction.TimeUnknown}, ValidFrom: extraction.ItemTime{Kind: extraction.TimeUnknown},
			Evidence: []extraction.ItemEvidence{{Alias: ev.EventID, Quote: q}}})
	}
	b, err := json.Marshal(extraction.ExtractionOutput{SchemaVersion: extraction.OutputSchemaVersion, Items: items})
	if err != nil {
		panic(err)
	}
	return b
}

func (g *fakeGen) always(st runner.Status, kinds ...string) {
	g.build = func(req runner.Request) runner.Result { return resultOf(req, st, outputFor(req, kinds...)) }
}

// ------------------------------------------------------------------ fake price seam

type fakePrice struct {
	table      string
	reserve    int64
	reserveErr error
	cost       int64
	costOK     bool
}

func (p *fakePrice) PriceTableID() string { return p.table }
func (p *fakePrice) Reserve(runner.Profile, runner.Request) (int64, error) {
	return p.reserve, p.reserveErr
}
func (p *fakePrice) Cost(runner.Profile, runner.Usage) (int64, bool) { return p.cost, p.costOK }

// ------------------------------------------------------------------ fault-injecting store

// chaos wraps a Store; before/after hooks run around the named method. A before hook returning an
// error aborts the call (a crash before the commit); an after hook may replace the result with an
// error (a lost reply: the commit happened) or perform side effects (a takeover).
type chaos struct {
	Store
	mu     sync.Mutex
	before map[string]func() error
	after  map[string]func(err error) error
	counts map[string]int
}

func newChaos(s Store) *chaos {
	return &chaos{Store: s, before: map[string]func() error{}, after: map[string]func(error) error{}, counts: map[string]int{}}
}
func (c *chaos) pre(name string) error {
	c.mu.Lock()
	c.counts[name]++
	h := c.before[name]
	c.mu.Unlock()
	if h != nil {
		return h()
	}
	return nil
}
func (c *chaos) post(name string, err error) error {
	c.mu.Lock()
	h := c.after[name]
	c.mu.Unlock()
	if h != nil {
		return h(err)
	}
	return err
}
func (c *chaos) n(name string) int { c.mu.Lock(); defer c.mu.Unlock(); return c.counts[name] }

// crashAfter makes the call report errCrash once its commit happened (the process "dies" there).
func (c *chaos) crashAfter(name string) {
	c.after[name] = func(err error) error {
		if err != nil {
			return err
		}
		return errCrash
	}
}
func (c *chaos) loseReply(name string) {
	c.after[name] = func(err error) error {
		if err != nil {
			return err
		}
		return errLost
	}
}

func (c *chaos) CaptureWindow(ctx context.Context, a model.Auth, job string, cp model.WindowCapture) (model.CaptureRef, error) {
	if err := c.pre("CaptureWindow"); err != nil {
		return model.CaptureRef{}, err
	}
	r, err := c.Store.CaptureWindow(ctx, a, job, cp)
	return r, c.post("CaptureWindow", err)
}
func (c *chaos) AdmitAndClaimFenced(ctx context.Context, a model.Auth, f model.ProcessingFence, req model.AdmitRequest) (model.Claim, error) {
	if err := c.pre("AdmitAndClaimFenced"); err != nil {
		return model.Claim{}, err
	}
	r, err := c.Store.AdmitAndClaimFenced(ctx, a, f, req)
	return r, c.post("AdmitAndClaimFenced", err)
}
func (c *chaos) AcceptAttemptResult(ctx context.Context, a model.Auth, res model.AttemptResult, p []byte, t model.ClaimToken) (storage.AcceptOutcome, error) {
	if err := c.pre("AcceptAttemptResult"); err != nil {
		return storage.AcceptOutcome{}, err
	}
	r, err := c.Store.AcceptAttemptResult(ctx, a, res, p, t)
	return r, c.post("AcceptAttemptResult", err)
}
func (c *chaos) FinishAttempt(ctx context.Context, a model.Auth, res model.AttemptResult, t model.ClaimToken) error {
	if err := c.pre("FinishAttempt"); err != nil {
		return err
	}
	return c.post("FinishAttempt", c.Store.FinishAttempt(ctx, a, res, t))
}
func (c *chaos) SelectOutput(ctx context.Context, a model.Auth, we model.WorkEpoch, att, sha string, t model.ClaimToken) (bool, error) {
	if err := c.pre("SelectOutput"); err != nil {
		return false, err
	}
	r, err := c.Store.SelectOutput(ctx, a, we, att, sha, t)
	return r, c.post("SelectOutput", err)
}
func (c *chaos) ReclaimAcceptedFenced(ctx context.Context, a model.Auth, f model.ProcessingFence, we model.WorkEpoch) (model.ClaimToken, error) {
	if err := c.pre("ReclaimAcceptedFenced"); err != nil {
		return 0, err
	}
	r, err := c.Store.ReclaimAcceptedFenced(ctx, a, f, we)
	return r, c.post("ReclaimAcceptedFenced", err)
}
func (c *chaos) RecordMapping(ctx context.Context, a model.Auth, rec model.MappingRecord, body []byte, f model.ProcessingFence) error {
	if err := c.pre("RecordMapping"); err != nil {
		return err
	}
	return c.post("RecordMapping", c.Store.RecordMapping(ctx, a, rec, body, f))
}
func (c *chaos) RejectAccepted(ctx context.Context, a model.Auth, rec model.SchemaInvalid, f model.ProcessingFence) error {
	if err := c.pre("RejectAccepted"); err != nil {
		return err
	}
	return c.post("RejectAccepted", c.Store.RejectAccepted(ctx, a, rec, f))
}

// ------------------------------------------------------------------ environment

type cutResult struct {
	M       model.SourceManifest
	Windows []model.WindowRef
	Wires   [][]byte
}

type env struct {
	t     *testing.T
	ctx   context.Context
	root  string
	st    *sqlite.Store
	raw   *sql.DB
	cfg   model.ExtractionConfig
	job   model.JobRecord
	tmpl  RequestTemplate
	gen   *fakeGen
	ps    *fakePrice
	cr    cutResult
	seg   int
	works map[int]model.WorkEpoch

	mu     sync.Mutex
	denied map[string]bool
	n      int
}

const conv = "c1"

func eventText(n int) string {
	return fmt.Sprintf("Fact %d says Mia is cat %d. %s", n, n, strings.Repeat("pad ", 70))
}

// newEnv builds the source (four events, one window each), the pinned config, a job and a work
// per window on demand. metered selects a metered ledger (price table pt-1, cost 777, reserve 1000).
func newEnv(t *testing.T, metered bool, sourceTime ...time.Time) *env {
	return newEnvSized(t, metered, 4, segBytes, sourceTime...)
}

// newEnvSized is newEnv with n chained events cut into windows of about seg bytes.
func newEnvSized(t *testing.T, metered bool, n, seg int, sourceTime ...time.Time) *env {
	t.Helper()
	e := &env{t: t, ctx: context.Background(), root: filepath.Join(t.TempDir(), "data"), seg: seg, works: map[int]model.WorkEpoch{}, denied: map[string]bool{}}
	b, err := blobfs.New(filepath.Join(e.root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if r.Operation == policy.SourceRead && e.denied[r.ObjectID] {
			return errors.New("denied by test gate")
		}
		return nil
	})
	e.st, err = sqlite.Open(e.ctx, e.root, b, gate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.st.Close() })
	e.raw, err = sql.Open("sqlite", "file:"+filepath.Join(e.root, "minerva.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.raw.Close() })

	t1 := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	if len(sourceTime) != 0 {
		t1 = sourceTime[0]
	}
	var evs []model.Event
	for i := 1; i <= n; i++ {
		parent := ""
		if i > 1 {
			parent = fmt.Sprintf("a/e%d", i-1)
		}
		evs = append(evs, model.Event{ID: fmt.Sprintf("a/e%d", i), ConversationID: conv, ExternalID: fmt.Sprintf("x-e%d", i), ParentID: parent, Role: "user", Kind: "text",
			Ordinal: int64(i), OccurredAt: &t1, Raw: []byte(`{}`), Locator: fmt.Sprintf("l:e%d", i), ArtifactID: "art1", Parts: []model.Part{{Kind: "text", Text: eventText(i)}}})
	}
	art := app.Artifact{ID: "art1", SpaceID: "a", Digest: hexSHA("d-art1"), Blob: hexSHA("s-a") + "/" + hexSHA("b-art1")}
	run, err := e.st.BeginImport(e.ctx, owner, "a", "chatgpt", "o1", "fp-art1", []app.Artifact{art})
	if err != nil {
		t.Fatal(err)
	}
	batch := app.Batch{Conversations: []model.Conversation{{ID: conv, SpaceID: "a", Provider: "chatgpt", Origin: "o1", ExternalID: "x-" + conv, Title: "t", ActiveLeafEventID: fmt.Sprintf("a/e%d", n)}}, Events: evs}
	if _, err := e.st.CommitBatch(e.ctx, owner, run, "a", batch); err != nil {
		t.Fatal(err)
	}
	if err := e.st.FinishImport(e.ctx, owner, run, "a", "completed", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.PutTimeBinding(e.ctx, owner, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}); err != nil {
		t.Fatal(err)
	}

	schema := extraction.OutputSchema()
	cs, err := runner.CompileSchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	e.tmpl = RequestTemplate{Instructions: "Extract beliefs from the conversation window.", Schema: schema}
	profile := runner.Profile{Kind: "fake", Model: "fake-m", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}
	e.gen = &fakeGen{profile: profile}
	e.ps = &fakePrice{costOK: metered}
	budget := model.BudgetLimits{Mode: model.BudgetSubscription, MaxCalls: model.Cap(100), MaxCallsPerWork: 3}
	if metered {
		e.ps.table, e.ps.reserve, e.ps.cost = "pt-1", 1000, 777
		budget = model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(1_000_000_000), MaxCallsPerWork: 3}
	}
	e.cr = e.cut()
	e.cfg = model.ExtractionConfig{Version: model.ConfigVersion, PromptSHA256: hexSHA(e.tmpl.Instructions), SchemaSHA256: shaOf(cs.Canonical()), OutputSchemaVer: extraction.OutputSchemaVersion,
		RunnerProfile: profile, RunnerProfileID: model.RunnerProfileDigest(profile), SegmentationSpec: segment.SpecSHA256(), SegmentBytes: seg,
		WireFormat: model.WireFormatVersion, VisibleParts: model.VisiblePartsVersion, MappingVersion: model.MappingVersion, ResolverVersion: model.ResolverVersion,
		ApplyPolicy: model.ApplyPolicyVersion, TimePolicy: model.TimePolicyVersion, TimeBindingSHA256: e.cr.M.TimeBindingSHA256, SourceNamespace: "b2-test"}
	e.job = e.newJob(fmt.Sprintf("ledger-%d", e.next()), budget)
	return e
}

func (e *env) next() int { e.n++; return e.n }

func (e *env) deny(ids ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.denied = map[string]bool{}
	for _, id := range ids {
		e.denied[id] = true
	}
}

// cut reads the source like the Executor must and cuts it with the production segment.Build.
func (e *env) cut() cutResult {
	e.t.Helper()
	o, err := e.st.ReadObservation(e.ctx, pa, "a", conv)
	if err != nil || o.Status != model.ReadOK {
		e.t.Fatalf("ReadObservation: %v %v", o.Status, err)
	}
	m := o.Manifest
	events := map[string]model.ManifestEvent{}
	for _, ev := range m.Path {
		events[ev.EventID] = ev
	}
	var parts []segment.Part
	err = storage.WithSliceReader(e.ctx, e.st, pa, func(read storage.SliceReader) error {
		for _, p := range m.Parts {
			ev := events[p.EventID]
			text, err := read(model.WindowSlice{EventID: p.EventID, Role: ev.Role, EventRevision: p.Revision, PartIndex: p.PartIndex, End: p.TextBytes, PartSHA256: p.TextSHA256})
			if err != nil {
				return err
			}
			parts = append(parts, segment.Part{EventID: p.EventID, Revision: p.Revision, PartIndex: p.PartIndex, Role: ev.Role, Speaker: ev.Speaker, Time: model.WireTime(ev.OccurredAt), Text: text})
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	res, err := segment.Build(m.ContextID, parts, e.seg)
	if err != nil {
		e.t.Fatal(err)
	}
	out := cutResult{}
	for i, sg := range res.Segments {
		w := model.WindowRef{Ordinal: i + 1, WireSHA256: shaOf(sg.Wire), WireBytes: len(sg.Wire)}
		for _, ev := range sg.Events {
			mp := m.Parts[ev.PartPos]
			me := events[mp.EventID]
			w.Slices = append(w.Slices, model.WindowSlice{Alias: ev.Alias, EventID: mp.EventID, Role: me.Role, EventRevision: mp.Revision, PartIndex: mp.PartIndex,
				Start: ev.Start, End: ev.End, Sliced: ev.Sliced, PartSHA256: mp.TextSHA256, OccurredAt: me.OccurredAt, Zone: me.Zone})
		}
		w.Key = model.ComputeWindowKey(model.WindowKeyInput{SegmentationSpec: segment.SpecSHA256(), SegmentBytes: e.seg, WireFormat: model.WireFormatVersion,
			ConversationID: m.ConversationID, ContextID: m.ContextID, WireSHA256: w.WireSHA256, Slices: w.KeySlices()})
		out.Windows = append(out.Windows, w)
		out.Wires = append(out.Wires, sg.Wire)
	}
	m.WindowSetDigest = model.ComputeWindowSetDigest(m.SourceDigest, segment.SpecSHA256(), e.seg, model.WireFormatVersion, out.Windows)
	m.Windows = out.Windows
	out.M = m
	if len(out.Windows) < 4 {
		e.t.Fatalf("fixture needs 4 windows, got %d", len(out.Windows))
	}
	return out
}

func (e *env) newJob(ledger string, b model.BudgetLimits) model.JobRecord {
	e.t.Helper()
	spec := model.JobSpec{SpaceID: "a", Principal: pa.Principal, Config: e.cfg, ConfigID: e.cfg.ID(), Scope: []string{conv}, LedgerID: ledger, Budget: b}
	if b.Mode == model.BudgetMetered {
		spec.PriceTableID = "pt-1"
	}
	rec, err := e.st.CreateJob(e.ctx, pa, spec)
	if err != nil {
		e.t.Fatal(err)
	}
	return rec
}

// work returns the WorkEpoch of window i, creating it under job (default: e.job).
func (e *env) work(i int, job ...model.JobRecord) model.WorkEpoch {
	e.t.Helper()
	j := e.job
	if len(job) > 0 {
		j = job[0]
	}
	w := e.cr.Windows[i]
	ws := model.WorkSpec{WorkKey: model.WorkKey("a", pa.Principal, conv, w.Key, j.ConfigID), SpaceID: "a", Principal: pa.Principal, ConversationID: conv, WindowKey: w.Key, ConfigID: j.ConfigID, Ordinal: w.Ordinal}
	rw, _, err := e.st.EnsureWork(e.ctx, pa, j.ID, ws)
	if err != nil {
		e.t.Fatal(err)
	}
	return model.WorkEpoch{WorkKey: rw.WorkKey, Epoch: rw.CurrentEpoch}
}

// exec builds an Executor over s. live=false gives nil Generator, PriceSeam and Template (a pure
// resume/finalize executor).
func (e *env) exec(s Store, ownerName string, live bool, mod ...func(*Config)) *Executor {
	e.t.Helper()
	c := Config{Owner: ownerName, LeaseTTL: 60 * time.Second}
	var g Generator
	var ps PriceSeam
	if live {
		t := e.tmpl
		c.Template = &t
		g, ps = e.gen, e.ps
	}
	for _, m := range mod {
		m(&c)
	}
	x, err := New(pa, s, g, ps, nil, c)
	if err != nil {
		e.t.Fatal(err)
	}
	return x
}

func (e *env) expire(job string) {
	e.t.Helper()
	if _, err := e.raw.ExecContext(e.ctx, "UPDATE extraction_jobs SET lease_expires_at=? WHERE id=?", pastTS, job); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.raw.QueryRowContext(e.ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (e *env) detail(we model.WorkEpoch) storage.WorkDetail {
	e.t.Helper()
	d, err := e.st.LoadWork(e.ctx, pa, we.WorkKey)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *env) attempts(we model.WorkEpoch) []model.AttemptRecord {
	e.t.Helper()
	var out []model.AttemptRecord
	for _, ep := range e.detail(we).Epochs {
		out = append(out, ep.Attempts...)
	}
	return out
}

func (e *env) outcome(we model.WorkEpoch) model.WindowOutcome {
	e.t.Helper()
	o, err := e.st.LoadOutcome(e.ctx, pa, we)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

func (e *env) totals(job model.JobRecord) model.LedgerTotals {
	e.t.Helper()
	t, err := e.st.LedgerTotals(e.ctx, pa, job.LedgerID)
	if err != nil {
		e.t.Fatal(err)
	}
	return t
}

// run is RunWindow that must succeed with a done disposition.
func (e *env) mustRun(x *Executor, we model.WorkEpoch) RunResult {
	e.t.Helper()
	r, err := x.RunWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != DispDone {
		e.t.Fatalf("RunWindow: %+v %v", r, err)
	}
	return r
}

func (e *env) noApplyRows() {
	e.t.Helper()
	for _, tbl := range []string{"beliefs", "belief_revisions", "request_receipts", "corrections"} {
		if n := e.count("SELECT count(*) FROM " + tbl); n != 0 {
			e.t.Fatalf("%d rows in %s: the executor must not apply anything", n, tbl)
		}
	}
	if n := e.count("SELECT count(*) FROM extraction_progress WHERE applied_manifest!=''"); n != 0 {
		e.t.Fatalf("applied manifest advanced")
	}
}

func wantReason(t *testing.T, err, class error, reason model.ReasonCode) {
	t.Helper()
	if !errors.Is(err, class) || model.ReasonOf(err) != reason {
		t.Fatalf("err = %v (reason %q), want %v/%q", err, model.ReasonOf(err), class, reason)
	}
}

func selectedOf(e *env, we model.WorkEpoch) string {
	for _, ep := range e.detail(we).Epochs {
		if ep.Epoch == we.Epoch {
			return ep.SelectedAttemptID
		}
	}
	return ""
}
