package sqlite

// E03: catch-up, consistent scans, ordered observations, terminal dispositions, import settledness.

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestE03SeqIsMonotonicForEveryStatusAndHasAFloor(t *testing.T) {
	f := newSFX(t)
	o1, o2 := f.observe(pa, "a", "sc"), f.observe(pa, "a", "sc")
	if o1.Seq < 1 || o2.Seq != o1.Seq+1 {
		t.Fatalf("seq %d %d", o1.Seq, o2.Seq)
	}
	f.deny("a/n2")
	den := f.observe(pa, "a", "sc")
	f.allow()
	gone := f.observe(pa, "a", "no-such-conversation")
	if den.Status != model.ReadDenied || gone.Status != model.ReadGone || den.Seq <= o2.Seq || gone.Seq <= den.Seq {
		t.Fatalf("every status needs a seq: %+v %+v", den, gone)
	}
	// the floor: a recorded observation with a large seq (as P2.1 callers and populated stores have)
	// lifts the counter for good
	if _, err := f.s.RecordObserved(f.ctx, pa, o2.Manifest, 100); err != nil {
		t.Fatal(err)
	}
	if o := f.observe(pa, "a", "sc2"); o.Seq != 101 {
		t.Fatalf("seq after a recorded 100: %d", o.Seq)
	}
	if n := f.count("SELECT seq FROM extraction_observe_seq WHERE space_id='a' AND principal='pa'"); n != 101 {
		t.Fatalf("stored counter %d", n)
	}
}

func TestE03DelayedStatusNeverOverwritesNewer(t *testing.T) {
	f := newSFX(t)
	f.deny("a/n2")
	oDenied := f.observe(pa, "a", "sc")
	f.allow()
	oOK := f.observeOK(pa, "a", "sc")
	if oOK.Seq <= oDenied.Seq {
		t.Fatal("fixture")
	}
	probe := f.str("SELECT last_probe_sha||'/'||last_probe_status||'/'||last_probe_reason FROM extraction_progress WHERE conversation_id='sc'")
	// the slow worker lands late: no effect, reported as stale
	f.deny("a/n2") // so that the late status is even true at the moment of writing
	err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadDenied, "", oDenied.Seq)
	f.allow()
	wantStale(t, err, model.ReasonStaleObservation)
	p, _ := f.s.Progress(f.ctx, pa, "a", "sc")
	if p.SourceStatus != model.ReadOK || p.ObservedSeq != oOK.Seq || p.ObservedManifest != oOK.Manifest.SourceDigest {
		t.Fatalf("late denied rolled the observation back: %+v", p)
	}
	if now := f.str("SELECT last_probe_sha||'/'||last_probe_status||'/'||last_probe_reason FROM extraction_progress WHERE conversation_id='sc'"); now != probe {
		t.Fatalf("last probe changed by a stale write: %s -> %s", probe, now)
	}
	// the other way round: an older ok observation after a newer denied status
	oOld := f.observe(pa, "a", "sc")
	f.deny("a/n2")
	oNew := f.observe(pa, "a", "sc")
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadDenied, "", oNew.Seq); err != nil {
		t.Fatal(err)
	}
	f.allow()
	_, err = f.s.RecordObserved(f.ctx, pa, oOld.Manifest, oOld.Seq)
	wantStale(t, err, model.ReasonStaleObservation)
	if p, _ := f.s.Progress(f.ctx, pa, "a", "sc"); p.SourceStatus != model.ReadDenied {
		t.Fatalf("older ok overwrote a newer denied: %+v", p)
	}
	// invalid statuses are still refused
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", "mystery", "", oNew.Seq+1); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad status: %v", err)
	}
}

func TestE03TerminalStatusNeedsAuthoritativeProof(t *testing.T) {
	f := newSFX(t)
	o := f.observe(pa, "a", "sc")
	for _, st := range []model.ReadStatus{model.ReadGone, model.ReadTombstoned, model.ReadDenied} {
		err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", st, "", o.Seq)
		wantReason(t, err, model.ErrConflict, model.ReasonSourceUnproven)
	}
	if n := f.count("SELECT count(*) FROM extraction_progress WHERE conversation_id='sc'"); n != 0 {
		t.Fatal("an unproven status wrote a row")
	}
	// ok is not recordable while the source is denied
	f.deny("a/n1")
	err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadOK, "", o.Seq+1)
	f.allow()
	wantReason(t, err, model.ErrConflict, model.ReasonSourceUnproven)
	// really deleted source: tombstoned is provable, gone is not (the conversation still exists)
	f.importConv("a", "chatgpt", "o1", "sc3", "artS3", "a/d1", []model.Event{f.event("sc3", "a/d1", "", "user", "text", 1, &t1, `{}`, "doomed")})
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "artS3"); err != nil {
		t.Fatal(err)
	}
	o3 := f.observe(pa, "a", "sc3")
	if o3.Status != model.ReadTombstoned {
		t.Fatalf("deleted source: %+v", o3)
	}
	wantReason(t, f.s.MarkSourceStatus(f.ctx, pa, "a", "sc3", model.ReadGone, "", o3.Seq), model.ErrConflict, model.ReasonSourceUnproven)
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc3", model.ReadTombstoned, model.ReasonSourceTombstoned, o3.Seq); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.s.Progress(f.ctx, pa, "a", "sc3"); p.SourceStatus != model.ReadTombstoned || p.AppliedManifest != "" || p.CanAdvanceApplied() {
		t.Fatalf("tombstoned progress %+v", p)
	}
	// unavailable is an explicit uncertainty and needs no proof
	o2 := f.observe(pa, "a", "sc2")
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc2", model.ReadUnavailable, "", o2.Seq); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.s.Progress(f.ctx, pa, "a", "sc2"); p.SourceStatus != model.ReadUnavailable {
		t.Fatalf("%+v", p)
	}
}

func TestE03IncompleteScanNeverProvesGone(t *testing.T) {
	f := newSFX(t)
	f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	// bounded refusal instead of an endless catch-up
	small, err := f.s.ScanProbes(f.ctx, pa, "a", model.ProbeScanLimits{MaxConversations: 1})
	if err != nil || small.Complete || small.Reason != model.ReasonScanTooLarge || len(small.Probes) != 0 {
		t.Fatalf("limited scan %+v %v", small, err)
	}
	few, err := f.s.ScanProbes(f.ctx, pa, "a", model.ProbeScanLimits{MaxEvents: 2})
	if err != nil || few.Complete || few.Reason != model.ReasonScanTooLarge {
		t.Fatalf("event-limited scan %+v %v", few, err)
	}
	d, err := f.s.DiffProbes(f.ctx, pa, "a", small)
	if err != nil || len(d.Missing) != 0 || len(d.New)+len(d.Changed) != 0 {
		t.Fatalf("an incomplete scan produced a verdict: %+v %v", d, err)
	}
	// a complete scan whose listing merely omits an existing conversation: Missing is a hint ...
	full := f.scan(pa, "a")
	omit := model.ProbeScan{SpaceID: "a", Complete: true, Probes: full.Probes[1:]}
	d, _ = f.s.DiffProbes(f.ctx, pa, "a", omit)
	if !sameSet(d.Missing, "sc") {
		t.Fatalf("missing %+v", d)
	}
	// ... and the authoritative read says it is still there: no terminal disposition
	o := f.observe(pa, "a", "sc")
	if o.Status != model.ReadOK {
		t.Fatalf("an omitted conversation exists: %+v", o)
	}
	wantReason(t, f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadGone, model.ReasonSourceGone, o.Seq), model.ErrConflict, model.ReasonSourceUnproven)
	if p, _ := f.s.Progress(f.ctx, pa, "a", "sc"); p.SourceStatus != model.ReadOK {
		t.Fatalf("%+v", p)
	}
	// a genuinely vanished conversation: scan complete + authoritative read -> gone
	f.exec("DELETE FROM occurrences WHERE event_id='a/m1'")
	f.exec("DELETE FROM event_revisions WHERE event_id='a/m1'")
	f.exec("DELETE FROM events WHERE id='a/m1'")
	f.exec("DELETE FROM contexts WHERE external_key='sc2'")
	f.exec("DELETE FROM conversations WHERE id='sc2'")
	d = f.diff(pa, "a")
	if !sameSet(d.Missing, "sc2") || d.Unchanged != 1 {
		t.Fatalf("vanished conversation: %+v", d)
	}
	g := f.observe(pa, "a", "sc2")
	if g.Status != model.ReadGone || g.Seq < 1 || len(g.Manifest.Parts) != 0 {
		t.Fatalf("authoritative read: %+v", g)
	}
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc2", model.ReadGone, model.ReasonSourceGone, g.Seq); err != nil {
		t.Fatal(err)
	}
	p, _ := f.s.Progress(f.ctx, pa, "a", "sc2")
	if p.SourceStatus != model.ReadGone || p.AppliedManifest != "" || p.Holes() != 0 && p.CanAdvanceApplied() {
		t.Fatalf("gone progress %+v", p)
	}
	if d := f.diff(pa, "a"); len(d.Missing) != 0 {
		t.Fatalf("a recorded gone must not be reported again: %+v", d)
	}
	// ListConversationProbes is a non-authoritative page API over the same signals
	var ids []string
	cur := ""
	for {
		ps, next, err := f.s.ListConversationProbes(f.ctx, pa, "a", cur, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ps {
			ids = append(ids, p.ConversationID)
		}
		if next == "" {
			break
		}
		cur = next
	}
	if len(ids) != 1 || ids[0] != "sc" {
		t.Fatalf("paged probes %v", ids)
	}
}

func TestE03SnapshotIgnoresMidScanChange(t *testing.T) {
	f := newSFX(t)
	f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	h2 := (&jfx{fx: f.fx, t: t}).handle()
	fired := false
	f.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if !fired && r.Operation == policy.SourceRead && r.ObjectID == "sc" {
			fired = true // while sc is probed (before sc2), sc2 changes through another handle
			if _, err := h2.db.ExecContext(f.ctx, "UPDATE conversations SET active_leaf_event_id='' WHERE id='sc2'"); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	scan := f.scan(pa, "a")
	f.allow()
	if !fired || !scan.Complete {
		t.Fatalf("fired=%v scan=%+v", fired, scan)
	}
	d, _ := f.s.DiffProbes(f.ctx, pa, "a", scan)
	if d.Unchanged != 2 || len(d.Changed) != 0 {
		t.Fatalf("the scan must show one consistent snapshot, not a mix: %+v", d)
	}
	if d := f.diff(pa, "a"); !sameSet(d.Changed, "sc2") {
		t.Fatalf("the next scan finds the change: %+v", d)
	}
}

func TestE03UnsettledImportFailedVersusCompleted(t *testing.T) {
	f := newSFX(t)
	x := f.event("cx", "a/x-1", "", "user", "text", 1, &t1, `{}`, "part of X written by the run that failed")
	y := f.event("cy", "a/y-1", "", "user", "text", 1, &t1, `{}`, "Y of the later completed run")
	f.importRun("a", "chatgpt", "o2", "cx", "artX", "a/x-1", []model.Event{x}, "failed")
	f.importRun("a", "chatgpt", "o2", "cy", "artY", "a/y-1", []model.Event{y}, "completed")
	sc := f.scan(pa, "a")
	for _, c := range []string{"cx", "cy"} {
		p, ok := probeOf(sc, c)
		if !ok || p.Status != model.ReadUnavailable || p.Reason != model.ReasonImportUnsettled || p.ProbeSHA256 != "" {
			t.Fatalf("%s: a failed run of the origin is not cleared by a completed one: %+v", c, p)
		}
	}
	if p, _ := probeOf(sc, "sc"); p.Status != model.ReadOK {
		t.Fatalf("another origin is settled: %+v", p)
	}
	d, _ := f.s.DiffProbes(f.ctx, pa, "a", sc)
	if !sameSet(d.Unsettled, "cx", "cy") || len(d.New) != 2 { // sc, sc2
		t.Fatalf("diff %+v", d)
	}
	o := f.observe(pa, "a", "cx")
	if o.Status != model.ReadUnavailable || o.Reason != model.ReasonImportUnsettled || len(o.Manifest.Parts) != 0 || o.Seq < 1 {
		t.Fatalf("observation of an unsettled conversation: %+v", o)
	}
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "cx", model.ReadUnavailable, model.ReasonImportUnsettled, o.Seq); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.s.Progress(f.ctx, pa, "a", "cx"); p.SourceStatus != model.ReadUnavailable {
		t.Fatalf("unsettled is unavailable, not gone or empty: %+v", p)
	}
	// a still running run is unsettled too
	f.importRun("a", "chatgpt", "o3", "cz", "artZ", "a/z-1", []model.Event{f.event("cz", "a/z-1", "", "user", "text", 1, &t1, `{}`, "z")}, "")
	if p, _ := probeOf(f.scan(pa, "a"), "cz"); p.Reason != model.ReasonImportUnsettled {
		t.Fatalf("running import: %+v", p)
	}
	// no work for any of them
	if f.count("SELECT count(*) FROM extraction_work") != 0 {
		t.Fatal("work for an unsettled conversation")
	}
}

func TestE03CatchUpAfterRestartWithoutHint(t *testing.T) {
	f := newSFX(t)
	f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	f.reopen()
	// the import-complete hint is lost; a new revision of the tail arrives out of band
	f.importConv("a", "chatgpt", "o1", "sc", "artS-r2", "a/n4", f.scEvents("n4 REVISED"))
	d := f.diff(pa, "a")
	if !sameSet(d.Changed, "sc") || d.Unchanged != 1 || len(d.New) != 0 {
		t.Fatalf("catch-up after restart: %+v", d)
	}
	o := f.observe(pa, "a", "sc")
	if o.Status != model.ReadOK || o.Manifest.Parts[3].Revision != 2 || o.Manifest.Parts[0].Revision != 1 {
		t.Fatalf("revisions %+v", o.Manifest.Parts)
	}
}

func TestE03ScopeAndPrincipalAreNotMixed(t *testing.T) {
	f := newSFX(t)
	f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	// another principal of the same space starts from nothing and has its own counter
	d2 := f.diff(pa2, "a")
	if !sameSet(d2.New, "sc", "sc2") || d2.Unchanged != 0 {
		t.Fatalf("pa2 inherits pa's progress: %+v", d2)
	}
	if o := f.observe(pa2, "a", "sc"); o.Seq != 1 {
		t.Fatalf("pa2 seq %d", o.Seq)
	}
	if d := f.diff(pa, "a"); d.Unchanged != 2 {
		t.Fatalf("pa's progress moved: %+v", d)
	}
	// another space: its own scope, its own counter
	f.observeOK(pb, "b", "cb")
	if d := f.diff(pb, "b"); d.Unchanged != 1 || len(d.New) != 0 {
		t.Fatalf("space b %+v", d)
	}
	if n := f.count("SELECT count(*) FROM extraction_observe_seq"); n != 3 {
		t.Fatalf("counters per (space, principal): %d", n)
	}
	if _, err := f.s.DiffProbes(f.ctx, pb, "a", model.ProbeScan{SpaceID: "a", Complete: true}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("diff of a foreign space: %v", err)
	}
	_ = app.RootContextID
}

func TestE03ConcurrentObservationsKeepOrder(t *testing.T) {
	f := newSFX(t)
	const n = 8
	seqs := make([]int64, n)
	var fns []func() error
	for i := 0; i < n; i++ {
		fns = append(fns, func() error {
			o, err := f.s.ReadObservation(f.ctx, pa, "a", "sc")
			seqs[i] = o.Seq
			return err
		})
	}
	for _, err := range race(fns...) {
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	for i := 1; i < n; i++ {
		if seqs[i] <= seqs[i-1] || seqs[0] < 1 {
			t.Fatalf("seqs not distinct and positive: %v", seqs)
		}
	}
	// two workers with different seqs race to write a status: the newer wins whatever the order
	f.deny("a/n2")
	lo, hi := f.observe(pa, "a", "sc"), f.observe(pa, "a", "sc")
	errs := race(
		func() error { return f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadDenied, "", lo.Seq) },
		func() error { return f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadDenied, "", hi.Seq) },
	)
	f.allow()
	for _, err := range errs {
		if err != nil && !(errors.Is(err, model.ErrStale) && model.ReasonOf(err) == model.ReasonStaleObservation) {
			t.Fatalf("unexpected: %v", err)
		}
	}
	if errs[1] != nil {
		t.Fatalf("the newest observation must apply: %v", errs[1])
	}
	if got := f.count("SELECT status_seq FROM extraction_progress WHERE conversation_id='sc'"); int64(got) != hi.Seq {
		t.Fatalf("status_seq %d, want %d", got, hi.Seq)
	}
}
