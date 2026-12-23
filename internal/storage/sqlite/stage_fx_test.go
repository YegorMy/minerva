package sqlite

// P2.2a (source / capture / durable observation) vectors E01-E06 of
// RFC-014-p2-2-acceptance-sol.md. Real SQLite in t.TempDir(); synthetic data only; no Runner, no network.
//
// ID  -> test table
//
//	E01 TestE01ManifestActivePathAndVisibleParts, TestE01OtherPrincipalAndSpaceSeeNothing,
//	    TestE01DeniedPathEventIsAStatusNotASubset, TestE01OffPathDenialDoesNotBlock, TestE01ReadSliceIsExactAndSafe
//	E02 TestE02RepeatScanReadsNoBodiesAndIsUnchanged, TestE02LeafChangeWithoutWatermark,
//	    TestE02RevokeAndDeleteWithoutNewRevision, TestE02BindingChangeMovesProbeAndDigest
//	E03 TestE03SeqIsMonotonicForEveryStatusAndHasAFloor, TestE03DelayedStatusNeverOverwritesNewer,
//	    TestE03TerminalStatusNeedsAuthoritativeProof, TestE03IncompleteScanNeverProvesGone,
//	    TestE03SnapshotIgnoresMidScanChange, TestE03UnsettledImportFailedVersusCompleted,
//	    TestE03CatchUpAfterRestartWithoutHint, TestE03ScopeAndPrincipalAreNotMixed, TestE03ConcurrentObservationsKeepOrder
//	E04 TestE04WindowsCoverTheSourceExactlyOnce, TestE04DigestsDependOnTheRightInputs,
//	    TestE04ZoneComesFromTheBindingScope, TestE04BindingMismatchRefusesBeforeDispatch, TestE04BindingAmbiguity;
//	    model: TestE04TimeBindingIdentityUnchanged, TestE04RenderWireBytes;
//	    extraction/segment (golden segmentation/1 reused by reference): TestWindowsEqualExperimentsVersion
//	E05 TestE05CaptureStoresGuardAndInput, TestE05AdmitUsesTheReturnedGuard, TestE05CorrectionsBeforeAndAfterCapture,
//	    TestE05StaleSourceAtCapture, TestE05ForgedCaptureIsRefused, TestE05CaptureIsIdempotentAndRefusesForeignGuard,
//	    TestE05ReopenReadsTheSameCapture; model/segment: TestE05RenderWireIsTheAuthoritativeEncoder,
//	    TestE05SegmentWireIsModelRenderWire
//	E06 TestE06MigrationOnPopulatedV6, TestE06MigrationsFiveAndSixAreUntouched, TestE06DeletedSourceLeavesNoTextCopy
//	reused by reference: J01-J18 (extraction_jobs_test.go), probes and contract tests of P2.0/P2.1.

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
	"testing"
	"time"

	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

var pa2 = model.Auth{Principal: "pa2", Spaces: []string{"a"}, Writable: true}

const (
	secretText = "SECRET-BRANCH-TEXT"
	segBytes   = 700
)

var (
	t1 = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	t2 = time.Date(2026, 3, 2, 10, 1, 0, 0, time.FixedZone("x", 3*3600)) // 07:01:00Z
)

// sfx is the P2.2a fixture: space a has conversations sc (branching, several parts, a long UTF-8
// part, an off-path secret branch) and sc2; space b has cb.
type sfx struct {
	*fx
	n int
}

func newSFX(t *testing.T) *sfx {
	t.Helper()
	f := &sfx{fx: newFx(t)}
	f.importConv("a", "chatgpt", "o1", "sc", "artS", "a/n4", f.scEvents("n4 base"))
	f.importConv("a", "chatgpt", "o1", "sc2", "artS2", "a/m1", []model.Event{
		f.event("sc2", "a/m1", "", "user", "text", 1, &t1, `{}`, "m1 text")})
	f.importConv("b", "chatgpt", "ob", "cb", "artB", "b/k1", []model.Event{
		f.event("cb", "b/k1", "", "user", "text", 1, &t1, `{}`, "k1 other space")})
	return f
}

func longText(tag string) string { return tag + " " + strings.Repeat("世é ", 700) + " LONGMARK" }

func (f *sfx) scEvents(tail string) []model.Event {
	return []model.Event{
		f.event("sc", "a/n1", "", "user", "text", 1, &t1, `{"author":{"name":"Alice"}}`, "n1 alpha"),
		f.event("sc", "a/n2", "a/n1", "assistant", "text", 2, &t2, `{}`, "n2 beta é", "!code:print(1)", "n2 gamma"),
		f.event("sc", "a/n3", "a/n2", "tool", "text", 3, &t2, `{}`, "tool output hidden"),
		f.event("sc", "a/n4", "a/n3", "user", "text", 4, nil, `{}`, longText(tail)),
		f.event("sc", "a/x1", "a/n1", "user", "text", 5, &t1, `{}`, secretText),
		f.event("sc", "a/x2", "a/x1", "assistant", "text", 6, &t2, `{}`, "secret reply"),
	}
}

// event builds an event; a part starting with "!code:" is an invisible code part.
func (f *sfx) event(conv, id, parent, role, kind string, ord int64, at *time.Time, raw string, parts ...string) model.Event {
	e := model.Event{ID: id, ConversationID: conv, ExternalID: "x-" + id, ParentID: parent, Role: role, Kind: kind, Ordinal: ord,
		OccurredAt: at, Raw: []byte(raw), Locator: "l:" + id}
	for _, p := range parts {
		if strings.HasPrefix(p, "!code:") {
			e.Parts = append(e.Parts, model.Part{Kind: "code", Text: strings.TrimPrefix(p, "!code:")})
			continue
		}
		e.Parts = append(e.Parts, model.Part{Kind: "text", Text: p})
	}
	return e
}

// importRun imports events of one conversation as one run and finishes it with status.
func (f *sfx) importRun(space, provider, origin, conv, art, leaf string, evs []model.Event, status string) string {
	f.t.Helper()
	a := app.Artifact{ID: art, SpaceID: space, Digest: hexSHA("d-" + art), Blob: hexSHA("s-"+space) + "/" + hexSHA("b-"+art)}
	run, err := f.s.BeginImport(f.ctx, owner, space, provider, origin, "fp-"+art, []app.Artifact{a})
	if err != nil {
		f.t.Fatal(err)
	}
	for i := range evs {
		evs[i].ArtifactID = art
	}
	batch := app.Batch{Conversations: []model.Conversation{{ID: conv, SpaceID: space, Provider: provider, Origin: origin, ExternalID: "x-" + conv, Title: "t", ActiveLeafEventID: leaf}}, Events: evs}
	if _, err := f.s.CommitBatch(f.ctx, owner, run, space, batch); err != nil {
		f.t.Fatal(err)
	}
	if status != "" {
		if err := f.s.FinishImport(f.ctx, owner, run, space, status, 0); err != nil {
			f.t.Fatal(err)
		}
	}
	return run
}

func (f *sfx) importConv(space, provider, origin, conv, art, leaf string, evs []model.Event) {
	f.t.Helper()
	f.importRun(space, provider, origin, conv, art, leaf, evs, "completed")
}

func (f *sfx) deny(ids ...string) {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	f.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && m[r.ObjectID] {
			return errors.New("denied by test gate")
		}
		return nil
	})
}
func (f *sfx) allow() { f.s.gate = nil }

func (f *sfx) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.s.db.QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (f *sfx) str(q string, args ...any) string {
	f.t.Helper()
	var v sql.NullString
	if err := f.s.db.QueryRowContext(f.ctx, q, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return v.String
}

func (f *sfx) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.s.db.ExecContext(f.ctx, q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *sfx) observe(a model.Auth, space, conv string) model.Observation {
	f.t.Helper()
	o, err := f.s.ReadObservation(f.ctx, a, space, conv)
	if err != nil {
		f.t.Fatalf("ReadObservation %s: %v", conv, err)
	}
	return o
}

// observeOK reads and records a successful observation.
func (f *sfx) observeOK(a model.Auth, space, conv string) model.Observation {
	f.t.Helper()
	o := f.observe(a, space, conv)
	if o.Status != model.ReadOK {
		f.t.Fatalf("observe %s: status %s (%s)", conv, o.Status, o.Reason)
	}
	if _, err := f.s.RecordObserved(f.ctx, a, o.Manifest, o.Seq); err != nil {
		f.t.Fatalf("RecordObserved %s: %v", conv, err)
	}
	return o
}

func (f *sfx) scan(a model.Auth, space string) model.ProbeScan {
	f.t.Helper()
	sc, err := f.s.ScanProbes(f.ctx, a, space, model.ProbeScanLimits{})
	if err != nil {
		f.t.Fatalf("ScanProbes: %v", err)
	}
	return sc
}

func (f *sfx) diff(a model.Auth, space string) model.ScanDiff {
	f.t.Helper()
	d, err := f.s.DiffProbes(f.ctx, a, space, f.scan(a, space))
	if err != nil {
		f.t.Fatalf("DiffProbes: %v", err)
	}
	return d
}

func probeOf(sc model.ProbeScan, conv string) (model.ConversationProbe, bool) {
	for _, p := range sc.Probes {
		if p.ConversationID == conv {
			return p, true
		}
	}
	return model.ConversationProbe{}, false
}

func sameSet(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	m := map[string]bool{}
	for _, g := range got {
		m[g] = true
	}
	for _, w := range want {
		if !m[w] {
			return false
		}
	}
	return true
}

func sliceFor(m model.SourceManifest, event string, part int) model.WindowSlice {
	for _, p := range m.Parts {
		if p.EventID == event && p.PartIndex == part {
			role := ""
			for _, e := range m.Path {
				if e.EventID == event {
					role = e.Role
				}
			}
			return model.WindowSlice{EventID: event, Role: role, EventRevision: p.Revision, PartIndex: part, End: p.TextBytes, PartSHA256: p.TextSHA256}
		}
	}
	return model.WindowSlice{}
}

// ------------------------------------------------------------ window cutting (test helper)

type cutResult struct {
	Obs     model.Observation
	M       model.SourceManifest // WindowSetDigest and Windows filled
	Windows []model.WindowRef
	Wires   [][]byte
}

func windowKeyOf(m model.SourceManifest, spec string, seg int, w model.WindowRef) model.WindowKey {
	return model.ComputeWindowKey(model.WindowKeyInput{SegmentationSpec: spec, SegmentBytes: seg, WireFormat: model.WireFormatVersion,
		ConversationID: m.ConversationID, ContextID: m.ContextID, WireSHA256: w.WireSHA256, Slices: w.KeySlices()})
}

// cutWindows reads the manifest like the stage will (ReadObservation, ReadSlice per whole part) and
// cuts it with the production segment.Build.
func (f *sfx) cutWindows(a model.Auth, space, conv string, seg int) cutResult {
	f.t.Helper()
	o := f.observe(a, space, conv)
	if o.Status != model.ReadOK {
		f.t.Fatalf("cut %s: status %s", conv, o.Status)
	}
	return f.cutFrom(a, o, seg)
}

func (f *sfx) cutFrom(a model.Auth, o model.Observation, seg int) cutResult {
	f.t.Helper()
	m := o.Manifest
	events := map[string]model.ManifestEvent{}
	for _, e := range m.Path {
		events[e.EventID] = e
	}
	var parts []segment.Part
	for _, p := range m.Parts {
		ev := events[p.EventID]
		text, err := f.s.ReadSlice(f.ctx, a, model.WindowSlice{EventID: p.EventID, Role: ev.Role, EventRevision: p.Revision, PartIndex: p.PartIndex, End: p.TextBytes, PartSHA256: p.TextSHA256})
		if err != nil {
			f.t.Fatalf("ReadSlice %s#%d: %v", p.EventID, p.PartIndex, err)
		}
		parts = append(parts, segment.Part{EventID: p.EventID, Revision: p.Revision, PartIndex: p.PartIndex, Role: ev.Role, Speaker: ev.Speaker, Time: model.WireEventTime(ev.OccurredAt, ev.SourceTime), Text: text})
	}
	res, err := segment.Build(m.ContextID, parts, seg)
	if err != nil {
		f.t.Fatalf("segment.Build: %v", err)
	}
	out := cutResult{Obs: o}
	spec := segment.SpecSHA256()
	for i, sg := range res.Segments {
		w := model.WindowRef{Ordinal: i + 1, WireSHA256: shaOf(sg.Wire), WireBytes: len(sg.Wire)}
		for _, e := range sg.Events {
			mp := m.Parts[e.PartPos]
			ev := events[mp.EventID]
			w.Slices = append(w.Slices, model.WindowSlice{Alias: e.Alias, EventID: mp.EventID, Role: ev.Role, EventRevision: mp.Revision, PartIndex: mp.PartIndex,
				Start: e.Start, End: e.End, Sliced: e.Sliced, PartSHA256: mp.TextSHA256, OccurredAt: ev.OccurredAt, SourceTime: ev.SourceTime, Zone: ev.Zone})
		}
		w.Key = windowKeyOf(m, spec, seg, w)
		out.Windows = append(out.Windows, w)
		out.Wires = append(out.Wires, sg.Wire)
	}
	m.WindowSetDigest = model.ComputeWindowSetDigest(m.SourceDigest, spec, seg, model.WireFormatVersion, out.Windows)
	m.Windows = out.Windows
	out.M = m
	return out
}

// ------------------------------------------------------------ jobs and captures

func stageConfig(bindingSHA string, seg int) model.ExtractionConfig {
	cfg := testConfig("")
	cfg.SegmentationSpec = segment.SpecSHA256()
	cfg.SegmentBytes = seg
	cfg.TimeBindingSHA256 = bindingSHA
	return cfg
}

func (f *sfx) newJob(a model.Auth, ledger string, cfg model.ExtractionConfig) model.JobRecord {
	f.t.Helper()
	spec := model.JobSpec{SpaceID: spaceOf(a), Principal: a.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: []string{"sc"}, LedgerID: ledger, Budget: subBudget(100, 3)}
	rec, err := f.s.CreateJob(f.ctx, a, spec)
	if err != nil {
		f.t.Fatalf("CreateJob: %v", err)
	}
	if _, err := f.s.AcquireProcessingLease(f.ctx, a, rec.ID, "owner-"+rec.ID, time.Hour); err != nil {
		f.t.Fatalf("AcquireProcessingLease: %v", err)
	}
	return rec
}

func (f *sfx) newWork(a model.Auth, rec model.JobRecord, conv string, w model.WindowRef) model.WorkEpoch {
	f.t.Helper()
	ws := model.WorkSpec{WorkKey: model.WorkKey(rec.SpaceID, rec.Principal, conv, w.Key, rec.ConfigID), SpaceID: rec.SpaceID, Principal: rec.Principal,
		ConversationID: conv, WindowKey: w.Key, ConfigID: rec.ConfigID, Ordinal: w.Ordinal}
	rw, _, err := f.s.EnsureWork(f.ctx, a, rec.ID, ws)
	if err != nil {
		f.t.Fatalf("EnsureWork: %v", err)
	}
	return model.WorkEpoch{WorkKey: rw.WorkKey, Epoch: rw.CurrentEpoch}
}

// expectedSources derives the guard sources of a window: one entry per event in order, the part
// hashes indexed by part index ("" for parts of the event outside the window).
func expectedSources(w model.WindowRef) []model.GuardSource {
	var out []model.GuardSource
	for _, sl := range w.Slices {
		if n := len(out); n == 0 || out[n-1].EventID != sl.EventID {
			out = append(out, model.GuardSource{EventID: sl.EventID, Revision: sl.EventRevision})
		}
		g := &out[len(out)-1]
		for len(g.PartSHA256) <= sl.PartIndex {
			g.PartSHA256 = append(g.PartSHA256, "")
		}
		g.PartSHA256[sl.PartIndex] = sl.PartSHA256
	}
	return out
}

func (f *sfx) capReq(a model.Auth, rec model.JobRecord, we model.WorkEpoch, cr cutResult, i int, conv string) model.WindowCapture {
	m := cr.M
	return model.WindowCapture{WorkEpoch: we, ConfigID: rec.ConfigID, Window: cr.Windows[i], WindowSet: cr.Windows, Input: cr.Wires[i],
		Guard: model.JobGuard{SpaceID: m.SpaceID, Principal: a.Principal, ConversationID: conv, WorkKey: we.WorkKey, Epoch: we.Epoch,
			SourceDigest: m.SourceDigest, WindowSetDigest: m.WindowSetDigest, WindowKey: cr.Windows[i].Key, ProbeSHA256: m.ProbeSHA256,
			ActiveLeaf: m.ActiveLeafEventID, Sources: expectedSources(cr.Windows[i])}}
}

// reseal recomputes every identity of a (possibly forged) capture so that only the lie remains.
func reseal(m model.SourceManifest, cfg model.ExtractionConfig, req *model.WindowCapture, idx int) {
	req.Window.WireSHA256, req.Window.WireBytes = shaOf(req.Input), len(req.Input)
	req.Window.Key = windowKeyOf(m, cfg.SegmentationSpec, cfg.SegmentBytes, req.Window)
	set := append([]model.WindowRef(nil), req.WindowSet...)
	if idx >= 0 {
		set[idx] = req.Window
	}
	req.WindowSet = set
	req.Guard.WindowKey = req.Window.Key
	req.Guard.WindowSetDigest = model.ComputeWindowSetDigest(req.Guard.SourceDigest, cfg.SegmentationSpec, cfg.SegmentBytes, model.WireFormatVersion, set)
}

// captureFx is the usual E05 setup: corpus binding, config, job, work for window i.
type captureFx struct {
	f   *sfx
	cr  cutResult
	cfg model.ExtractionConfig
	rec model.JobRecord
	we  model.WorkEpoch
	req model.WindowCapture
}

func (f *sfx) captureSetup(window int) *captureFx {
	f.t.Helper()
	if _, err := f.s.PutTimeBinding(f.ctx, owner, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}); err != nil {
		f.t.Fatalf("PutTimeBinding: %v", err)
	}
	cr := f.cutWindows(pa, "a", "sc", segBytes)
	if len(cr.Windows) < 3 {
		f.t.Fatalf("fixture must give several windows, got %d", len(cr.Windows))
	}
	cfg := stageConfig(cr.M.TimeBindingSHA256, segBytes)
	f.n++
	rec := f.newJob(pa, fmt.Sprintf("ledger-%d", f.n), cfg)
	we := f.newWork(pa, rec, "sc", cr.Windows[window])
	return &captureFx{f: f, cr: cr, cfg: cfg, rec: rec, we: we, req: f.capReq(pa, rec, we, cr, window, "sc")}
}

func (c *captureFx) capture() (model.CaptureRef, error) {
	return c.f.s.CaptureWindow(c.f.ctx, pa, c.rec.ID, c.req)
}

func (c *captureFx) mustCapture() model.CaptureRef {
	c.f.t.Helper()
	ref, err := c.capture()
	if err != nil {
		c.f.t.Fatalf("CaptureWindow: %v", err)
	}
	return ref
}

// nothingStored asserts that a refused capture left no trace: no capture row, no epoch guard, no attempt.
func (c *captureFx) nothingStored() {
	c.f.t.Helper()
	if n := c.f.count("SELECT count(*) FROM extraction_captures WHERE work_key=?", c.we.WorkKey); n != 0 {
		c.f.t.Fatalf("%d capture rows after a refused capture", n)
	}
	if g := c.f.str("SELECT guard_sha FROM extraction_epochs WHERE work_key=? AND epoch=?", c.we.WorkKey, c.we.Epoch); g != "" {
		c.f.t.Fatalf("epoch guard set after a refused capture: %s", g)
	}
	if n := c.f.count("SELECT count(*) FROM extraction_attempts WHERE work_key=?", c.we.WorkKey); n != 0 {
		c.f.t.Fatalf("attempts after a refused capture: %d", n)
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func wantStale(t *testing.T, err error, reason model.ReasonCode) {
	t.Helper()
	if !errors.Is(err, model.ErrStale) || model.ReasonOf(err) != reason {
		t.Fatalf("want stale %s, got %v (reason %q)", reason, err, model.ReasonOf(err))
	}
}

func fileContains(t *testing.T, path string, needle string) bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(b, []byte(needle))
}

func dbFilesContain(t *testing.T, root, needle string) bool {
	t.Helper()
	for _, n := range []string{"minerva.db", "minerva.db-wal"} {
		p := filepath.Join(root, n)
		if _, err := os.Stat(p); err == nil && fileContains(t, p, needle) {
			return true
		}
	}
	return false
}
