package sqlite

// E04 (windows, digests, zone, binding) and E05 (capture, guard, corrections, forgery, reopen).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/model"
)

func (f *sfx) putBinding(kind, id, zone string) string {
	f.t.Helper()
	sha, err := f.s.PutTimeBinding(f.ctx, owner, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: kind, ScopeID: id, Zone: zone})
	if err != nil {
		f.t.Fatalf("PutTimeBinding: %v", err)
	}
	return sha
}

func TestE04WindowsCoverTheSourceExactlyOnce(t *testing.T) {
	f := newSFX(t)
	cr := f.cutWindows(pa, "a", "sc", segBytes)
	if len(cr.Windows) < 3 {
		t.Fatalf("windows: %d", len(cr.Windows))
	}
	type pk struct {
		e string
		i int
	}
	next := map[pk]int{}
	sawSlice, sawMultiPartWindow := false, false
	for wi, w := range cr.Windows {
		var wire model.WireConversation
		if err := json.Unmarshal(cr.Wires[wi], &wire); err != nil {
			t.Fatal(err)
		}
		if len(wire.Events) != len(w.Slices) || wire.ContextID != cr.M.ContextID || w.WireSHA256 != shaOf(cr.Wires[wi]) || w.WireBytes != len(cr.Wires[wi]) || w.WireBytes > segBytes {
			t.Fatalf("window %d wire", wi)
		}
		sawMultiPartWindow = sawMultiPartWindow || len(w.Slices) > 1
		for si, sl := range w.Slices {
			k := pk{sl.EventID, sl.PartIndex}
			if sl.Start != next[k] { // absolute offsets, contiguous, no overlap, no gap
				t.Fatalf("part %v: slice starts at %d, expected %d", k, sl.Start, next[k])
			}
			next[k] = sl.End
			sawSlice = sawSlice || sl.Sliced
			text, err := f.s.ReadSlice(f.ctx, pa, sl)
			if err != nil || !utf8.Valid(text) || wire.Events[si].Text != string(text) || wire.Events[si].EventID != model.WireAlias(sl.EventID, sl.EventRevision, sl.PartIndex, sl.Sliced, sl.Start, sl.End) || sl.Alias != wire.Events[si].EventID {
				t.Fatalf("window %d slice %d: %v", wi, si, err)
			}
		}
		if windowKeyOf(cr.M, segment.SpecSHA256(), segBytes, w) != w.Key {
			t.Fatalf("window %d key is not reproducible", wi)
		}
	}
	for _, p := range cr.M.Parts {
		if next[pk{p.EventID, p.PartIndex}] != p.TextBytes {
			t.Fatalf("part %s#%d covered up to %d of %d", p.EventID, p.PartIndex, next[pk{p.EventID, p.PartIndex}], p.TextBytes)
		}
	}
	if !sawSlice || !sawMultiPartWindow {
		t.Fatal("the fixture must exercise slicing and multi-part windows")
	}
	// reproducible: the same source cut twice gives the same bytes, hashes and keys
	again := f.cutWindows(pa, "a", "sc", segBytes)
	if jsonOf(again.Windows) != jsonOf(cr.Windows) || again.M.WindowSetDigest != cr.M.WindowSetDigest {
		t.Fatal("windows are not reproducible")
	}
	// the golden segmentation/1 test (extraction/segment) pins the cut itself; the sliced alias form is the spec's
	sl := cr.Windows[len(cr.Windows)-1].Slices[0]
	if sl.Sliced && !strings.Contains(sl.Alias, "@") {
		t.Fatalf("alias %s", sl.Alias)
	}
}

func TestE04DigestsDependOnTheRightInputs(t *testing.T) {
	f := newSFX(t)
	a := f.cutWindows(pa, "a", "sc", 700)
	b := f.cutWindows(pa, "a", "sc", 900)
	if a.M.SourceDigest != b.M.SourceDigest {
		t.Fatal("SourceDigest must not depend on the windows")
	}
	if a.M.WindowSetDigest == b.M.WindowSetDigest || len(a.Windows) == len(b.Windows) && a.Windows[0].Key == b.Windows[0].Key {
		t.Fatal("WindowSetDigest and keys must depend on the cut")
	}
	// the display ordinal is not an identity
	re := append([]model.WindowRef(nil), a.Windows...)
	for i := range re {
		re[i].Ordinal = 100 - i
	}
	if model.ComputeWindowSetDigest(a.M.SourceDigest, segment.SpecSHA256(), 700, model.WireFormatVersion, re) != a.M.WindowSetDigest || windowKeyOf(a.M, segment.SpecSHA256(), 700, re[0]) != a.Windows[0].Key {
		t.Fatal("display ordinal changed an identity")
	}
	// an append changes the source and the window set but not the prefix events' revisions
	extra := append(f.scEvents("n4 base"), f.event("sc", "a/n5", "a/n4", "assistant", "text", 7, &t2, `{}`, "n5 appended reply"))
	f.importConv("a", "chatgpt", "o1", "sc", "artS-r2", "a/n5", extra)
	c := f.cutWindows(pa, "a", "sc", 700)
	if c.M.SourceDigest == a.M.SourceDigest || c.M.WindowSetDigest == a.M.WindowSetDigest || c.M.ActiveLeafEventID != "a/n5" || c.M.Path[0].Revision != 1 {
		t.Fatalf("append: %+v", c.M.ActiveLeafEventID)
	}
	// a binding change moves the digest, ConfigID and WorkKey but not the bytes or window keys
	bind := f.putBinding("corpus", "corpus-1", "Europe/Moscow")
	d := f.cutWindows(pa, "a", "sc", 700)
	if d.M.TimeBindingSHA256 != bind || d.M.SourceDigest == c.M.SourceDigest {
		t.Fatal("binding must be part of the source digest")
	}
	for i := range d.Windows {
		if d.Windows[i].Key != c.Windows[i].Key || d.Windows[i].WireSHA256 != c.Windows[i].WireSHA256 {
			t.Fatalf("window %d: bytes or key moved with the binding", i)
		}
	}
	cfgA, cfgB := stageConfig(c.M.TimeBindingSHA256, 700), stageConfig(d.M.TimeBindingSHA256, 700)
	if cfgA.ID() == cfgB.ID() || model.WorkKey("a", "pa", "sc", d.Windows[0].Key, cfgA.ID()) == model.WorkKey("a", "pa", "sc", d.Windows[0].Key, cfgB.ID()) {
		t.Fatal("a new binding must be a new ConfigID and WorkKey")
	}
}

func TestE04ZoneComesFromTheBindingScope(t *testing.T) {
	f := newSFX(t)
	zones := func(cr cutResult) map[string]string {
		z := map[string]string{}
		for _, w := range cr.Windows {
			for _, s := range w.Slices {
				z[s.EventID] = s.Zone
			}
		}
		return z
	}
	// unknown: the host zone is never substituted
	t.Setenv("TZ", "Pacific/Auckland")
	if z := zones(f.cutWindows(pa, "a", "sc", 700)); z["a/n1"] != "" || z["a/n2"] != "" || z["a/n4"] != "" {
		t.Fatalf("unknown zone: %v", z)
	}
	f.putBinding("corpus", "corpus-1", "Europe/Moscow")
	cr := f.cutWindows(pa, "a", "sc", 700)
	if z := zones(cr); z["a/n1"] != "Europe/Moscow" || z["a/n2"] != "Europe/Moscow" || z["a/n4"] != "" { // n4 has no time
		t.Fatalf("corpus zone: %v", z)
	}
	if z := zones(f.cutWindows(pa, "a", "sc2", 700)); z["a/m1"] != "Europe/Moscow" {
		t.Fatalf("sc2 zone: %v", z)
	}
	f.putBinding("source", "sc", "Asia/Tokyo")
	if z := zones(f.cutWindows(pa, "a", "sc", 700)); z["a/n1"] != "Asia/Tokyo" || z["a/n2"] != "Asia/Tokyo" {
		t.Fatalf("source zone: %v", z)
	}
	if z := zones(f.cutWindows(pa, "a", "sc2", 700)); z["a/m1"] != "Europe/Moscow" {
		t.Fatalf("a source binding of sc leaked into sc2: %v", z)
	}
	// the zone reaches the stored window (and so the mapper), the event bytes do not change
	cr2 := f.cutWindows(pa, "a", "sc", 700)
	if cr2.Windows[0].Key != cr.Windows[0].Key {
		t.Fatal("zone is not part of the window key")
	}
}

func TestE04BindingMismatchRefusesBeforeDispatch(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	c.cfg.TimeBindingSHA256 = hexSHA("a different binding")
	rec := f.newJob(pa, "ledger-mismatch", c.cfg)
	we := f.newWork(pa, rec, "sc", c.cr.Windows[0])
	c.rec, c.we = rec, we
	c.req = f.capReq(pa, rec, we, c.cr, 0, "sc")
	_, err := c.capture()
	wantReason(t, err, model.ErrConflict, model.ReasonConfigMismatch)
	c.nothingStored()
}

func TestE04BindingAmbiguity(t *testing.T) {
	f := newSFX(t)
	f.putBinding("corpus", "c1", "Europe/Moscow")
	f.putBinding("corpus", "c2", "Asia/Tokyo")
	_, _, err := f.s.EffectiveTimeBinding(f.ctx, pa, "a", "chatgpt", "o1", "sc")
	wantReason(t, err, model.ErrConflict, model.ReasonBindingAmbiguous)
	o := f.observe(pa, "a", "sc")
	if o.Status != model.ReadUnavailable || o.Reason != model.ReasonBindingAmbiguous || len(o.Manifest.Parts) != 0 {
		t.Fatalf("ambiguous binding must not yield a manifest: %+v", o)
	}
	if p, _ := probeOf(f.scan(pa, "a"), "sc"); p.Status != model.ReadUnavailable || p.Reason != model.ReasonBindingAmbiguous {
		t.Fatalf("probe %+v", p)
	}
	// a source-scope binding is unambiguous for its conversation
	src := f.putBinding("source", "sc", "America/New_York")
	b, sha, err := f.s.EffectiveTimeBinding(f.ctx, pa, "a", "chatgpt", "o1", "sc")
	if err != nil || sha != src || b.Zone != "America/New_York" {
		t.Fatalf("source binding: %+v %v", b, err)
	}
	// owner-only writes, validated bindings, idempotent puts, unknown without any
	good := model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "c1", Zone: "Europe/Moscow"}
	if _, err := f.s.PutTimeBinding(f.ctx, pa, "a", good); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("non-owner put: %v", err)
	}
	bad := good
	bad.Zone = "Mars/Olympus"
	if _, err := f.s.PutTimeBinding(f.ctx, owner, "a", bad); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad zone: %v", err)
	}
	if sha, err := f.s.PutTimeBinding(f.ctx, owner, "a", good); err != nil || sha != good.SHA256() {
		t.Fatalf("idempotent put: %v", err)
	}
	tb, sha0, err := f.s.EffectiveTimeBinding(f.ctx, pa, "a", "chatgpt", "other-origin", "x")
	if err != nil || sha0 != "" || tb != (model.TimeBinding{}) {
		t.Fatalf("unknown binding: %+v %q %v", tb, sha0, err)
	}
	if n := f.count("SELECT count(*) FROM extraction_time_binding WHERE active=1 AND scope_kind='corpus'"); n != 2 {
		t.Fatalf("active corpus rows %d", n)
	}
}

// ----------------------------------------------------------------------------- E05

func TestE05CaptureStoresGuardAndInput(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(1)
	ref := c.mustCapture()
	g := ref.Guard
	if g.SourceDigest != c.cr.M.SourceDigest || g.WindowSetDigest != c.cr.M.WindowSetDigest || g.ActiveLeaf != "a/n4" || g.WorkKey != c.we.WorkKey || g.Epoch != c.we.Epoch ||
		g.SpaceID != "a" || g.Principal != "pa" || g.ConversationID != "sc" || g.WindowKey != c.cr.Windows[1].Key || g.ProbeSHA256 != c.cr.M.ProbeSHA256 {
		t.Fatalf("guard %+v", g)
	}
	if jsonOf(g.Sources) != jsonOf(expectedSources(c.cr.Windows[1])) || len(g.CorrectionsSeen) != 0 {
		t.Fatalf("guard sources %s", jsonOf(g.Sources))
	}
	if ref.GuardSHA256 != g.SHA256() || ref.InputSHA256 != shaOf(c.cr.Wires[1]) || ref.WorkEpoch != c.we {
		t.Fatalf("ref %+v", ref)
	}
	// durable before any dispatch: epoch guard, capture row, artifact under the epoch root
	if f.str("SELECT guard_sha FROM extraction_epochs WHERE work_key=? AND epoch=?", c.we.WorkKey, c.we.Epoch) != ref.GuardSHA256 {
		t.Fatal("epoch guard not stored")
	}
	var gj model.JobGuard
	if err := json.Unmarshal([]byte(f.str("SELECT guard_json FROM extraction_epochs WHERE work_key=?", c.we.WorkKey)), &gj); err != nil || gj.SHA256() != ref.GuardSHA256 {
		t.Fatalf("stored guard: %v", err)
	}
	row := f.str("SELECT job_id||'|'||config_id||'|'||window_key||'|'||source_digest||'|'||window_set_digest||'|'||wire_sha256||'|'||guard_sha FROM extraction_captures WHERE work_key=? AND epoch=?", c.we.WorkKey, c.we.Epoch)
	want := strings.Join([]string{c.rec.ID, c.rec.ConfigID, string(c.cr.Windows[1].Key), g.SourceDigest, g.WindowSetDigest, ref.InputSHA256, ref.GuardSHA256}, "|")
	if row != want {
		t.Fatalf("capture row\n got %s\nwant %s", row, want)
	}
	body, err := f.s.ReadArtifact(f.ctx, pa, ref.InputSHA256, model.EpochRoot(c.we))
	if err != nil || !bytes.Equal(body, c.cr.Wires[1]) {
		t.Fatalf("stored wire bytes: %v", err)
	}
	if f.str("SELECT kind FROM extraction_artifacts WHERE sha256=?", ref.InputSHA256) != "window_input" {
		t.Fatal("artifact kind")
	}
	deps := f.count("SELECT count(*) FROM extraction_artifact_roots WHERE sha256=? AND root_kind='source_event'", ref.InputSHA256)
	if deps != len(g.Sources) {
		t.Fatalf("source deps %d, guard sources %d", deps, len(g.Sources))
	}
	// hash/ref/offset only: no text in the capture row
	dump := f.str("SELECT c.window_json||s.window_set_json||c.guard_json FROM extraction_captures c JOIN extraction_window_sets s ON s.sha256=c.window_set_sha256 WHERE c.work_key=?", c.we.WorkKey)
	for _, leak := range []string{"n2 beta", "n2 gamma", "LONGMARK", "n1 alpha", secretText} {
		if strings.Contains(dump, leak) {
			t.Fatalf("capture row holds text %q", leak)
		}
	}
	// no dispatch side effects
	if f.count("SELECT count(*) FROM extraction_attempts")+f.count("SELECT count(*) FROM extraction_ledger") != 0 {
		t.Fatal("capture created attempts or ledger rows")
	}
	// the transaction is not held: another handle writes straight away
	h2 := (&jfx{fx: f.fx, t: t}).handle()
	if _, err := h2.db.ExecContext(f.ctx, "UPDATE extraction_jobs SET state=state WHERE id=?", c.rec.ID); err != nil {
		t.Fatal(err)
	}
}

func TestE05AdmitUsesTheReturnedGuard(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	ref := c.mustCapture()
	req := model.AdmitRequest{WorkEpoch: c.we, AttemptID: "att-1", Fingerprint: "fp-1", Guard: ref.Guard}
	cl, err := f.s.AdmitAndClaimFenced(f.ctx, pa, processingFence(t, f.s, c.rec.ID), req)
	if err != nil || cl.Attempt.ID != "att-1" || cl.Token < 1 {
		t.Fatalf("admit with the returned guard: %+v %v", cl, err)
	}
	// the guard stored by capture is the guard of the attempt
	if f.str("SELECT guard_sha FROM extraction_attempts WHERE id='att-1'") != ref.GuardSHA256 {
		t.Fatal("attempt guard differs from the capture guard")
	}
	// a different guard for the same (work, epoch) is refused
	c2 := f.captureSetup2(2)
	ref2 := c2.mustCapture()
	other := ref2.Guard
	other.ProbeSHA256 = hexSHA("another probe")
	_, err = f.s.AdmitAndClaimFenced(f.ctx, pa, processingFence(t, f.s, c2.rec.ID), model.AdmitRequest{WorkEpoch: c2.we, AttemptID: "att-2", Fingerprint: "fp-1", Guard: other})
	wantReason(t, err, model.ErrConflict, model.ReasonRequestConflict)
}

// captureSetup2 is a second window of an already prepared fixture (own job).
func (f *sfx) captureSetup2(window int) *captureFx {
	f.t.Helper()
	cr := f.cutWindows(pa, "a", "sc", segBytes)
	cfg := stageConfig(cr.M.TimeBindingSHA256, segBytes)
	f.n++
	rec := f.newJob(pa, fmt.Sprintf("ledger-%d", f.n), cfg)
	we := f.newWork(pa, rec, "sc", cr.Windows[window])
	return &captureFx{f: f, cr: cr, cfg: cfg, rec: rec, we: we, req: f.capReq(pa, rec, we, cr, window, "sc")}
}

func (f *sfx) addCorrection(id string, events ...string) {
	f.t.Helper()
	f.exec("INSERT INTO corrections(id,space_id,body,outcome,author,recorded_at) VALUES(?,?,?,?,?,?)", id, "a", "{}", "x", "t", "2026-03-02T00:00:00Z")
	for _, e := range events {
		f.exec("INSERT INTO correction_guard(correction_id,event_id,event_revision,part_index,utf8_start,utf8_end) VALUES(?,?,?,NULL,NULL,NULL)", id, e, 1)
	}
}

func TestE05CorrectionsBeforeAndAfterCapture(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0) // contains n1
	last := len(c.cr.Windows) - 1
	f.addCorrection("c-before", "a/n1")
	ref := c.mustCapture()
	if strings.Join(ref.Guard.CorrectionsSeen, ",") != "c-before" {
		t.Fatalf("corrections seen at capture: %v", ref.Guard.CorrectionsSeen)
	}
	// a window that does not touch n1 sees no correction of n1
	c2 := f.captureSetup2(last)
	for _, sl := range c2.cr.Windows[last].Slices {
		if sl.EventID == "a/n1" {
			t.Fatal("fixture: the last window contains n1")
		}
	}
	if ref2 := c2.mustCapture(); len(ref2.Guard.CorrectionsSeen) != 0 {
		t.Fatalf("unrelated window saw %v", ref2.Guard.CorrectionsSeen)
	}
	ids, err := f.s.CorrectionsAffecting(f.ctx, pa, "a", expectedSources(c.cr.Windows[0]))
	if err != nil || strings.Join(ids, ",") != "c-before" {
		t.Fatalf("CorrectionsAffecting %v %v", ids, err)
	}
	// a correction after capture is not added after the fact
	f.addCorrection("c-after", "a/n1")
	got, err := f.s.LoadCapture(f.ctx, pa, c.we)
	if err != nil || strings.Join(got.Guard.CorrectionsSeen, ",") != "c-before" {
		t.Fatalf("loaded guard %v %v", got.Guard.CorrectionsSeen, err)
	}
	again := c.mustCapture() // replay does not re-snapshot the corrections
	if jsonOf(again) != jsonOf(ref) {
		t.Fatalf("replay changed the capture:\n%s\n%s", jsonOf(again), jsonOf(ref))
	}
	chk, err := f.s.RecheckCapture(f.ctx, pa, c.we)
	if err != nil || chk.Current || chk.Reason != model.ReasonGuardCorrectionNew || chk.WorkEpoch != c.we {
		t.Fatalf("recheck %+v %v", chk, err)
	}
	if chk2, err := f.s.RecheckCapture(f.ctx, pa, c2.we); err != nil || !chk2.Current || chk2.Reason != "" {
		t.Fatalf("unrelated window recheck %+v %v", chk2, err)
	}
	ids, _ = f.s.CorrectionsAffecting(f.ctx, pa, "a", expectedSources(c.cr.Windows[0]))
	if strings.Join(ids, ",") != "c-after,c-before" {
		t.Fatalf("both corrections affect the window: %v", ids)
	}
	if _, err := f.s.CorrectionsAffecting(f.ctx, pb, "a", expectedSources(c.cr.Windows[0])); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign space: %v", err)
	}
}

func TestE05StaleSourceAtCapture(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	// the path changes between the read and the capture
	f.exec("UPDATE conversations SET active_leaf_event_id='a/x2' WHERE id='sc'")
	_, err := c.capture()
	wantStale(t, err, model.ReasonGuardPathChanged)
	c.nothingStored()
	f.exec("UPDATE conversations SET active_leaf_event_id='a/n4' WHERE id='sc'")
	// the right is revoked
	f.deny("a/n2")
	_, err = c.capture()
	f.allow()
	wantStale(t, err, model.ReasonGuardSourceDenied)
	c.nothingStored()
	// untouched source: capture works again
	if _, err := c.capture(); err != nil {
		t.Fatalf("capture of the unchanged source: %v", err)
	}
	// a stale second work: old bytes + old guard after a new revision of a part
	c2 := f.captureSetup2(2)
	f.importConv("a", "chatgpt", "o1", "sc", "artS-r2", "a/n4", f.scEvents("n4 CHANGED"))
	_, err = c2.capture()
	wantStale(t, err, model.ReasonGuardSourceChanged)
	c2.nothingStored()
	// the stored capture of the first window is judged by Recheck, not rewritten
	chk, err := f.s.RecheckCapture(f.ctx, pa, c.we)
	if err != nil || chk.Current || chk.Reason != model.ReasonGuardSourceChanged && chk.Reason != model.ReasonGuardPathChanged {
		t.Fatalf("recheck after a source change: %+v %v", chk, err)
	}
	if got, err := f.s.LoadCapture(f.ctx, pa, c.we); err != nil || !bytes.Equal(got.Input, c.cr.Wires[0]) {
		t.Fatalf("the earlier capture must stay as captured: %v", err)
	}
}

func TestRecheckCaptureKeepsMissingAndForeignWorkRefusals(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	if _, err := f.s.RecheckCapture(f.ctx, pa, c.we); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing capture: %v", err)
	}
	if _, err := f.s.LoadCapture(f.ctx, pa, c.we); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing full capture: %v", err)
	}
	c.mustCapture()
	if _, err := f.s.RecheckCapture(f.ctx, pb, c.we); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign recheck: %v", err)
	}
	if _, err := f.s.LoadCapture(f.ctx, pb, c.we); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign full capture: %v", err)
	}
}

func TestE05ForgedCaptureIsRefused(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	forged := func(name string, mut func(r *model.WindowCapture), reason model.ReasonCode) {
		t.Helper()
		req := c.req
		req.WindowSet = append([]model.WindowRef(nil), c.req.WindowSet...)
		req.Window.Slices = append([]model.WindowSlice(nil), c.req.Window.Slices...)
		mut(&req)
		reseal(c.cr.M, c.cfg, &req, 0)
		// a real work and guard that match the forged identities, so the refusal has to come from the
		// server-side render and not from an earlier WorkKey/WindowKey mismatch
		we := f.newWork(pa, c.rec, "sc", req.Window)
		req.WorkEpoch, req.Guard.WorkKey, req.Guard.Epoch = we, we.WorkKey, we.Epoch
		_, err := f.s.CaptureWindow(f.ctx, pa, c.rec.ID, req)
		defer func() {
			if f.count("SELECT count(*) FROM extraction_captures WHERE work_key=?", we.WorkKey) != 0 || f.str("SELECT guard_sha FROM extraction_epochs WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch) != "" {
				t.Errorf("%s: refused capture left state", name)
			}
		}()
		if reason == "" {
			if !errors.Is(err, model.ErrInvalid) && !errors.Is(err, model.ErrDenied) && !errors.Is(err, model.ErrConflict) {
				t.Fatalf("%s: %v", name, err)
			}
		} else {
			wantReason(t, err, model.ErrConflict, reason)
		}
		c.nothingStored()
	}
	forged("changed text", func(r *model.WindowCapture) {
		r.Input = bytes.Replace(r.Input, []byte("n1 alpha"), []byte("n1 ALPHA"), 1)
	}, model.ReasonCaptureMismatch)
	forged("changed role", func(r *model.WindowCapture) {
		r.Input = bytes.Replace(r.Input, []byte(`"role":"user"`), []byte(`"role":"assistant"`), 1)
		r.Window.Slices[0].Role = "assistant"
	}, model.ReasonCaptureMismatch)
	forged("swapped alias", func(r *model.WindowCapture) {
		if len(r.Window.Slices) < 2 {
			t.Fatal("fixture")
		}
		a0, a1 := r.Window.Slices[0].Alias, r.Window.Slices[1].Alias
		r.Window.Slices[0].Alias, r.Window.Slices[1].Alias = a1, a0
		in := bytes.ReplaceAll(r.Input, []byte(a0), []byte("@@"))
		in = bytes.ReplaceAll(in, []byte(a1), []byte(a0))
		r.Input = bytes.ReplaceAll(in, []byte("@@"), []byte(a1))
	}, model.ReasonCaptureMismatch)
	forged("extra event in the wire", func(r *model.WindowCapture) {
		r.Input = bytes.Replace(r.Input, []byte(`"events":[`), []byte(`"events":[{"event_id":"a/n3#1/0","role":"user","speaker":null,"time":null,"text":"injected"},`), 1)
	}, model.ReasonCaptureMismatch)
	forged("off-path event", func(r *model.WindowCapture) {
		r.Window.Slices = []model.WindowSlice{{Alias: "a/x1#1/0", EventID: "a/x1", Role: "user", EventRevision: 1, End: len(secretText), PartSHA256: shaOf([]byte(secretText)), OccurredAt: &t1}}
		r.Input, _ = model.RenderWire(model.WireConversation{ConversationID: r.Window.Slices[0].EventID, ContextID: c.cr.M.ContextID,
			Events: []model.WireEvent{{EventID: "a/x1#1/0", Role: "user", Time: model.WireTime(&t1), Text: secretText}}})
	}, model.ReasonCaptureMismatch)
	{
		req := c.req
		req.Guard.WindowSetDigest = hexSHA("forged set digest")
		_, err := f.s.CaptureWindow(f.ctx, pa, c.rec.ID, req)
		wantReason(t, err, model.ErrConflict, model.ReasonCaptureMismatch)
		c.nothingStored()
	}
	{
		req := c.req
		req.WindowSet = req.WindowSet[1:] // a window missing from the set: gap in the coverage
		req.Guard.WindowSetDigest = model.ComputeWindowSetDigest(req.Guard.SourceDigest, c.cfg.SegmentationSpec, c.cfg.SegmentBytes, model.WireFormatVersion, req.WindowSet)
		_, err := f.s.CaptureWindow(f.ctx, pa, c.rec.ID, req)
		if !errors.Is(err, model.ErrConflict) && !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("incomplete window set: %v", err)
		}
		c.nothingStored()
	}
	{
		req := c.req
		req.ConfigID = hexSHA("another config")
		_, err := f.s.CaptureWindow(f.ctx, pa, c.rec.ID, req)
		wantReason(t, err, model.ErrConflict, model.ReasonConfigMismatch)
		c.nothingStored()
	}
	{
		req := c.req
		req.Guard.Principal = "pb"
		if _, err := f.s.CaptureWindow(f.ctx, pa, c.rec.ID, req); !errors.Is(err, model.ErrDenied) {
			t.Fatalf("guard of another principal: %v", err)
		}
		if _, err := f.s.CaptureWindow(f.ctx, pb, c.rec.ID, c.req); !errors.Is(err, model.ErrDenied) {
			t.Fatalf("another principal captures into this job: %v", err)
		}
		c.nothingStored()
	}
	if _, err := c.capture(); err != nil { // the honest capture still works
		t.Fatal(err)
	}
}

func TestE05CaptureIsIdempotentAndRefusesForeignGuard(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	r1, r2 := c.mustCapture(), c.mustCapture()
	if jsonOf(r1) != jsonOf(r2) || f.count("SELECT count(*) FROM extraction_captures") != 1 {
		t.Fatal("replay must return the same capture")
	}
	// a second job of the same config replays the very same capture of the shared work
	rec2 := f.newJob(pa, "ledger-job2", c.cfg)
	we2 := f.newWork(pa, rec2, "sc", c.cr.Windows[0])
	if we2 != c.we {
		t.Fatalf("work coalescing: %+v %+v", we2, c.we)
	}
	if r3, err := f.s.CaptureWindow(f.ctx, pa, rec2.ID, c.req); err != nil || jsonOf(r3) != jsonOf(r1) {
		t.Fatalf("second job: %v", err)
	}
	if f.count("SELECT count(*) FROM extraction_captures") != 1 {
		t.Fatal("second capture row")
	}
	// an epoch that already carries another guard (admitted without a capture) refuses the capture
	c2 := f.captureSetup2(1)
	foreign := guardFor(c2.rec, c2.we, "a/n1")
	if _, err := f.s.AdmitAndClaimFenced(f.ctx, pa, processingFence(t, f.s, c2.rec.ID), model.AdmitRequest{WorkEpoch: c2.we, AttemptID: "att-foreign", Fingerprint: "fp-1", Guard: foreign}); err != nil {
		t.Fatal(err)
	}
	_, err := c2.capture()
	wantReason(t, err, model.ErrConflict, model.ReasonRequestConflict)
	if f.count("SELECT count(*) FROM extraction_captures WHERE work_key=?", c2.we.WorkKey) != 0 {
		t.Fatal("capture stored over a foreign guard")
	}
}

func TestE05ReopenReadsTheSameCapture(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(1)
	inWindow := c.cr.Windows[1].Slices[0].EventID
	f.addCorrection("c-before", inWindow)
	ref := c.mustCapture()
	f.addCorrection("c-after", inWindow)
	f.reopen()
	got, err := f.s.LoadCapture(f.ctx, pa, c.we)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Input, c.cr.Wires[1]) || jsonOf(got.Window) != jsonOf(c.cr.Windows[1]) || jsonOf(got.WindowSet) != jsonOf(c.cr.Windows) ||
		jsonOf(got.Guard) != jsonOf(ref.Guard) || got.ConfigID != c.rec.ConfigID || got.WorkEpoch != c.we {
		t.Fatalf("capture after reopen differs:\n%s\n%s", jsonOf(got.Guard), jsonOf(ref.Guard))
	}
	if strings.Join(got.Guard.CorrectionsSeen, ",") != "c-before" {
		t.Fatalf("recaptured corrections: %v", got.Guard.CorrectionsSeen)
	}
	for _, s := range got.Window.Slices { // the zone reaches the stored window
		if s.OccurredAt != nil && s.Zone != "Europe/Moscow" {
			t.Fatalf("zone %q", s.Zone)
		}
	}
	for name, a := range map[string]model.Auth{"other principal": pb, "owner principal": owner} {
		if _, err := f.s.LoadCapture(f.ctx, a, c.we); !errors.Is(err, model.ErrDenied) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// current authorization applies to the stored text
	f.deny(inWindow)
	if g, err := f.s.LoadCapture(f.ctx, pa, c.we); !errors.Is(err, model.ErrDenied) || g.Input != nil {
		t.Fatalf("revoked source: %v", err)
	}
	chk, err := f.s.RecheckCapture(f.ctx, pa, c.we)
	f.allow()
	if err != nil || chk.Current || chk.Reason != model.ReasonGuardSourceDenied {
		t.Fatalf("recheck under revocation %+v %v", chk, err)
	}
	_ = utf8.RuneError
}
