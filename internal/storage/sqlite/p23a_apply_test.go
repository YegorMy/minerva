package sqlite

// RFC-014 P2.3a phase A RED vectors: apply intent, claim/fence, guarded first apply, replay,
// installation, lineage, static refusals. Real SQLite in t.TempDir(), synthetic data, no Runner,
// no network. Spec: RFC-014-p2-3a-4a-types.md sections 0-2, 6, 7; -decisions.md D1-D4;
// -types-sol-review.md R1-R3; RFC-014-p2-3-acceptance-sol.md A01-A10.
//
// Time is controlled by expiring the claim in SQL (no sleeps). A lost reply is injected with the
// Store.faultAfterCommit seam; a crash before commit with faultBeforeCommit. The tests match the
// transaction op by strings.Contains(op, "apply_guarded"), so the implementation names its ops
// apply_intent, apply_claim, apply_guarded, apply_outcome.
//
// Mapping bodies are built by mappingBodyBytes below (model.EncodeMappingBody, final format).
//
// vector                                                                  -> test
//
//	A01 intent: plan artifact (AND deps), immutable record, units planned    TestA01_IntentStoresPlanArtifactAndIsIdempotent
//	A01 forged work/output/principal/guard/fences/members: 0 writes           TestA01_IntentRefusalsWriteNothing
//	A01 plan members must be exactly one unit of the stored mapping           TestA01_PlanMembersMustBeOneUnitOfTheStoredMapping
//	A01 same input after crash = same record; fences are audit only           TestA01_RetryAfterLostReplyReturnsTheSameRecord
//	A01 members vs the FINAL mapping_body format                              TestA01_PlanMembersBelongToStoredMapping_FinalFormat
//	A02 rememberTx options, no nested commit, atomic across members            TestA02_RememberTxHonoursOptionsAndRollsBack
//	A02 apply write bytes = Remember bytes (same receipt on replay)            TestA02_ApplyMembersAreRememberWrites
//	A03 source edit / correction / revoke / deletion before commit: 0 writes  TestA03_StaleOrDeniedBeforeCommitWritesNothing
//	A04 group rolls back when a member is not what the plan needs; item ok    TestA04_GroupRollsBackAndSingleItemKeepsCandidate
//	A05 takeover: new fence, late A cannot apply or write an outcome           TestA05_TakeoverChangesFenceAndLateWorkerIsFenced
//	R2  outcome needs the LIVE claim (seq 0, expired, other apply, committed)  TestR2_OutcomeIsACASOnTheLiveClaim
//	A05 ClaimApply states; committed replay after lease expiry, revoke         TestA05_ClaimStatesAndCommittedReplay
//	A06 valid empty window: first guard, empty_applied marker, no receipts      TestA06_ValidEmptyWindowFirstInstall
//	A06 all_rejected stays a hole                                              TestA06_AllRejectedIsAHole
//	A06 independent units, partial window not active, resume finishes it       TestA06_PartialWindowResumesOnlyItsOwnUnits
//	A07 lost reply -> reopen -> replay reads the same receipt, no duplicate    TestA07_LostReplyReplayReadsTheSameReceipt
//	A07 crash before commit leaves nothing, retry commits once                 TestA07_CrashBeforeCommitLeavesNothing
//	A07/R3 missing receipt / owned / digest / install / receipts w/o marker    TestA07_PartialLinkageIsApplyPartial
//	A07/R3 committed replay detects deleted source or revoked right            TestA07_CommittedReplayDetectsDeletedSourceAndRevoke
//	A08 Sol: two units of one window + another window never stale; lineage++   TestA08_SolExampleTwoUnitsAndSecondWindowNeverStale
//	A08 applied_manifest only when EVERY window of the observed manifest        TestA08_AppliedManifestAdvancesOnlyWhenEveryWindowIsComplete
//	A09 plan artifact deps AND, hash-only after deletion, foreign principal     TestA09_PlanArtifactDependenciesAndDeletion
//	A09 migration 009 registered and upgrades version 8                         TestA09_Migration009
//	A10 replacement/retire/uninstall/ownership version: held_policy_disabled   TestA10_StaticRefusalsInTheStorage
//	A10 no committed/empty_applied marker from RecordApplyOutcome alone         TestA10_OutcomeCannotCreateACommit
//	R1  other ConfigID installed (A, empty A, partial A) -> new segment_bytes   TestR1_OtherConfigInstalledRefusesTheWholeConversation
//	R1  second install of an installed window under a new epoch                TestR1_NewEpochOfAnInstalledWindowIsRefused
//	R1  changed SourceDigest after the first install                           TestR1_ChangedSourceDigestIsHeldPolicyDisabled

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"aluna/minerva/migrations"
	"aluna/minerva/model"
)

// ------------------------------------------------------------------ fixture

type afx struct {
	*pfx
	j *pjob
}

func newAFX(t *testing.T) *afx {
	f := newPFX(t)
	return &afx{pfx: f, j: f.newPJob("A")}
}

// mappingBodyBytes is the single place that encodes a mapping body (model.EncodeMappingBody).
func mappingBodyBytes(outcome string, ms []model.PlanMember) []byte {
	b := model.MappingBody{Version: model.MappingBodyVersion, Outcome: outcome}
	for _, m := range ms {
		var spans []model.SpanRef
		for _, e := range m.Write.Evidence {
			if e.Span != nil {
				spans = append(spans, *e.Span)
			}
		}
		b.Members = append(b.Members, model.MappingMember{Member: m, Spans: spans})
		b.Dispositions = append(b.Dispositions, model.MappingDisposition{LocalID: m.Key.Local})
	}
	if outcome == model.MappingAllRejected {
		b.Dispositions = []model.MappingDisposition{{LocalID: "r1", Rejected: true, Reason: model.ReasonQuoteNotFound}}
	}
	raw, err := model.EncodeMappingBody(b)
	if err != nil {
		panic(err)
	}
	return raw
}

type awin struct {
	*pwin
	a   *afx
	idx int
	ms  []model.PlanMember
}

func (a *afx) win(i int) *awin { return a.winOf(a.j, i) }

func (a *afx) winOf(j *pjob, i int) *awin {
	a.t.Helper()
	return &awin{pwin: j.selected(i), a: a, idx: i}
}

func (w *awin) member(local, status string, sup ...string) model.PlanMember {
	sl := w.j.cr.Windows[w.idx].Slices[0]
	m := model.PlanMember{Key: model.MemberKey{WorkKey: w.we.WorkKey, Epoch: w.we.Epoch, Kind: model.MemberWrite, Local: local}, Status: status,
		Write: model.BeliefWrite{SpaceID: "a", Statement: "stmt " + local, RecordKind: model.RecordFact, Basis: model.BasisReported, Status: status,
			Evidence: []model.EvidenceRef{{Span: &model.SpanRef{EventID: sl.EventID, Revision: sl.EventRevision, PartIndex: sl.PartIndex, Start: 0, End: 2}}}}}
	for _, s := range sup {
		m.SupersedesKeys = append(m.SupersedesKeys, model.MemberKey{WorkKey: w.we.WorkKey, Epoch: w.we.Epoch, Kind: model.MemberWrite, Local: s})
	}
	return m
}

func (w *awin) item(local string) model.PlanMember { return w.member(local, model.PlanStatusActive) }

// group is a born-superseded predecessor and its active successor.
func (w *awin) group(pred, succ string) []model.PlanMember {
	return []model.PlanMember{w.member(pred, model.PlanStatusSuperseded), w.member(succ, model.PlanStatusActive, pred)}
}

func units(us ...[]model.PlanMember) []model.PlanMember {
	var out []model.PlanMember
	for _, u := range us {
		out = append(out, u...)
	}
	return out
}

func one(m model.PlanMember) []model.PlanMember { return []model.PlanMember{m} }

// mapAs records the mapping of the selected output.
func (w *awin) mapAs(outcome string, ms []model.PlanMember) *awin {
	w.a.t.Helper()
	total, acc, rej := len(ms), len(ms), 0
	if outcome == "all_rejected" {
		total, acc, rej = 1, 0, 1
	}
	body := mappingBodyBytes(outcome, ms)
	r := w.mapping(outcome, total, acc, rej, body)
	if err := w.j.f.s.RecordMapping(w.j.f.ctx, pa, r, body, w.j.fence); err != nil {
		w.a.t.Fatalf("RecordMapping %s: %v", outcome, err)
	}
	w.ms = ms
	return w
}

func (w *awin) outputs() []model.PlanOutput {
	return []model.PlanOutput{{WorkKey: w.we.WorkKey, Epoch: w.we.Epoch, OutputSHA256: w.sha}}
}

func (w *awin) sources() []model.PlanSource {
	return []model.PlanSource{{ConversationID: "sc", SourceDigest: w.ref.Guard.SourceDigest}}
}

func (w *awin) plan(unit []model.PlanMember) model.ApplyPlan {
	kind := model.PlanItem
	if len(unit) > 1 {
		kind = model.PlanGroup
	}
	return model.ApplyPlan{Version: model.ApplyPlanVersion, Kind: kind, SpaceID: "a", Principal: pa.Principal, ConfigID: w.j.rec.ConfigID,
		Outputs: w.outputs(), Members: unit, Sources: w.sources()}
}

// emptyPlan is the valid empty replacement-form: one output, nothing else, ownership version 0.
func (w *awin) emptyPlan() model.ApplyPlan {
	return model.ApplyPlan{Version: model.ApplyPlanVersion, Kind: model.PlanReplacement, SpaceID: "a", Principal: pa.Principal, ConfigID: w.j.rec.ConfigID,
		Outputs: w.outputs(), Sources: w.sources(), SetID: model.ComputeSetID(w.outputs(), nil)}
}

func (w *awin) guard(p model.ApplyPlan) model.ApplyGuard {
	set := model.SetGuard{SpaceID: p.SpaceID, Principal: p.Principal, ConfigID: p.ConfigID, SetID: p.SetID,
		Sources: []model.SourceConfirm{{ConversationID: "sc", SourceDigest: w.ref.Guard.SourceDigest, Status: model.ReadOK}}}
	return model.ApplyGuard{Parts: []model.JobGuard{w.ref.Guard}, Set: set}
}

func (w *awin) intent(p model.ApplyPlan) model.ApplyIntent {
	return model.ApplyIntent{JobID: w.j.rec.ID, Plan: p, Guard: w.guard(p),
		WorkFences: []model.WorkFence{{WorkKey: w.we.WorkKey, Epoch: w.we.Epoch, ClaimSeq: int64(w.claim.Token)}}}
}

func (a *afx) record(w *awin, p model.ApplyPlan) (model.ApplyRecord, error) {
	return a.s.RecordApplyIntent(a.ctx, pa, w.intent(p))
}

func (a *afx) mustRecord(w *awin, p model.ApplyPlan) model.ApplyRecord {
	a.t.Helper()
	rec, err := a.record(w, p)
	if err != nil {
		a.t.Fatalf("RecordApplyIntent: %v", err)
	}
	return rec
}

func (a *afx) claim(s *Store, id, owner string) model.ApplyFence {
	a.t.Helper()
	f, err := s.ClaimApply(a.ctx, pa, id, owner, time.Hour)
	if err != nil {
		a.t.Fatalf("ClaimApply %s: %v", owner, err)
	}
	return f
}

// commit records, claims and applies one unit; every step must succeed.
func (a *afx) commit(w *awin, unit []model.PlanMember) (model.ApplyRecord, model.GuardedApplyResult) {
	a.t.Helper()
	var p model.ApplyPlan
	if unit == nil {
		p = w.emptyPlan()
	} else {
		p = w.plan(unit)
	}
	rec := a.mustRecord(w, p)
	fe := a.claim(a.s, rec.ApplyID, "w1")
	res, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err != nil {
		a.t.Fatalf("ApplyGuarded: %v", err)
	}
	return rec, res
}

type snapT struct {
	applies, units, committedUnits, owned, installs, lineage, planArtifacts, receipts int
	wm                                                                                [3]int64
}

func (a *afx) snap() snapT {
	a.t.Helper()
	return snapT{
		a.tryCount("SELECT count(*) FROM extraction_applies"),
		a.tryCount("SELECT count(*) FROM extraction_window_units"),
		a.tryCount("SELECT count(*) FROM extraction_window_units WHERE state='committed'"),
		a.tryCount("SELECT count(*) FROM extraction_owned"),
		a.tryCount("SELECT count(*) FROM extraction_window_install"),
		a.tryCount("SELECT count(*) FROM extraction_lineage"),
		a.tryCount("SELECT count(*) FROM extraction_artifacts WHERE kind='apply_plan'"),
		a.tryCount("SELECT count(*) FROM request_receipts WHERE request_id LIKE 'xa2:%'"),
		allWatermarks(a.t, a.s),
	}
}

func (a *afx) beliefs() int { return a.tryCount("SELECT count(*) FROM belief_revisions") }

func (a *afx) wantSame(before snapT, what string) {
	a.t.Helper()
	if now := a.snap(); now != before {
		a.t.Fatalf("%s changed durable state:\nbefore %+v\nafter  %+v", what, before, now)
	}
}

func wantApplyReason(t *testing.T, err error, class error, reason model.ReasonCode, what string) {
	t.Helper()
	if err == nil || !errors.Is(err, class) || model.ReasonOf(err) != reason {
		t.Fatalf("%s: want %v/%q, got %v (reason %q)", what, class, reason, err, model.ReasonOf(err))
	}
}

func (a *afx) applyState(id string) string {
	return a.str("SELECT state FROM extraction_applies WHERE apply_id=?", id)
}

func (a *afx) expireClaim(id string) {
	a.exec("UPDATE extraction_applies SET claim_expires_at=? WHERE apply_id=?", pastTS, id)
}

// ------------------------------------------------------------------ A01

func TestA01_IntentStoresPlanArtifactAndIsIdempotent(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	u0, u1 := w.item("m1"), w.item("m2")
	w.mapAs("mapped", units(one(u0), one(u1)))
	p := w.plan(one(u0))
	in := w.intent(p)
	rec, err := a.s.RecordApplyIntent(a.ctx, pa, in)
	if err != nil {
		t.Fatalf("RecordApplyIntent: %v", err)
	}
	if rec.ApplyID != model.ApplyID(p) || rec.PlanSHA256 != p.SHA256() || rec.State != model.ApplyIntended || rec.Kind != model.PlanItem ||
		rec.JobID != w.j.rec.ID || rec.Principal != pa.Principal || rec.GuardSHA256 != in.Guard.SHA256() ||
		rec.SetGuardSHA256 != in.Guard.Set.SHA256() || rec.WorkFencesSHA256 != model.WorkFencesSHA256(in.WorkFences) || rec.Outcome != "" {
		t.Fatalf("record %+v", rec)
	}
	if rec.PlanArtifact != shaOf(p.CanonicalJSON()) {
		t.Fatalf("plan artifact %q is not the sha of the canonical plan bytes", rec.PlanArtifact)
	}
	// the plan artifact: kind apply_plan, root apply, AND deps = the events of the epoch guard
	if n := a.count("SELECT count(*) FROM extraction_artifacts WHERE sha256=? AND kind='apply_plan'", rec.PlanArtifact); n != 1 {
		t.Fatalf("%d plan artifacts", n)
	}
	if n := a.count("SELECT count(*) FROM extraction_artifact_roots WHERE sha256=? AND root_kind='apply' AND root_id=?", rec.PlanArtifact, rec.ApplyID); n != 1 {
		t.Fatalf("%d apply roots", n)
	}
	want := map[string]bool{}
	for _, s := range w.ref.Guard.Sources {
		want[s.EventID] = true
	}
	if n := a.count("SELECT count(*) FROM extraction_artifact_roots WHERE sha256=? AND root_kind='source_event'", rec.PlanArtifact); n != len(want) || n == 0 {
		t.Fatalf("%d source deps, want %d", n, len(want))
	}
	for id := range want {
		if a.count("SELECT count(*) FROM extraction_artifact_roots WHERE sha256=? AND root_kind='source_event' AND root_id=?", rec.PlanArtifact, id) != 1 {
			t.Fatalf("dependency %s missing", id)
		}
	}
	body, err := a.s.ReadArtifact(a.ctx, pa, rec.PlanArtifact, model.ArtifactRoot{Kind: "apply", ID: rec.ApplyID})
	if err != nil || !bytes.Equal(body, p.CanonicalJSON()) {
		t.Fatalf("plan artifact read: %v", err)
	}
	// ALL units of the window are planned from the stored mapping; only this one is bound
	if n := a.count("SELECT count(*) FROM extraction_window_units WHERE work_key=? AND epoch=? AND state='planned'", w.we.WorkKey, w.we.Epoch); n != 2 {
		t.Fatalf("%d planned units, want 2", n)
	}
	if n := a.count("SELECT count(*) FROM extraction_window_units WHERE work_key=? AND apply_id=?", w.we.WorkKey, rec.ApplyID); n != 1 {
		t.Fatalf("%d units bound to the apply", n)
	}
	if a.applyState(rec.ApplyID) != model.ApplyIntended || a.count("SELECT claim_seq FROM extraction_applies WHERE apply_id=?", rec.ApplyID) != 0 {
		t.Fatal("a recorded intent is unclaimed")
	}
	// same input = same record, nothing new
	before := a.snap()
	rec2, err := a.s.RecordApplyIntent(a.ctx, pa, in)
	if err != nil || jsonOf(rec2) != jsonOf(rec) {
		t.Fatalf("repeat: %v\n%s\n%s", err, jsonOf(rec2), jsonOf(rec))
	}
	a.wantSame(before, "repeating the same intent")
	got, gp, err := a.s.LoadApply(a.ctx, pa, rec.ApplyID)
	if err != nil || jsonOf(got) != jsonOf(rec) || !bytes.Equal(gp.CanonicalJSON(), p.CanonicalJSON()) {
		t.Fatalf("LoadApply: %v", err)
	}
	// the second unit is a separate immutable intent over the same window
	rec3 := a.mustRecord(w, w.plan(one(u1)))
	if rec3.ApplyID == rec.ApplyID || a.count("SELECT count(*) FROM extraction_window_units WHERE work_key=? AND apply_id<>''", w.we.WorkKey) != 2 {
		t.Fatal("second unit")
	}
}

func TestA01_IntentRefusalsWriteNothing(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	u0, u1 := w.item("m1"), w.item("m2")
	w.mapAs("mapped", units(one(u0), one(u1)))
	before := a.snap()
	other := strings.Repeat("e", 64)
	cases := []struct {
		name string
		auth model.Auth
		mut  func(in *model.ApplyIntent)
		is   error
	}{
		{"forged output sha", pa, func(in *model.ApplyIntent) { in.Plan.Outputs[0].OutputSHA256 = other }, model.ErrConflict},
		{"forged work key", pa, func(in *model.ApplyIntent) { in.Plan.Outputs[0].WorkKey = other }, nil},
		{"epoch that is not current", pa, func(in *model.ApplyIntent) { in.Plan.Outputs[0].Epoch = 2 }, nil},
		{"statement changed", pa, func(in *model.ApplyIntent) { in.Plan.Members[0].Write.Statement = "forged" }, model.ErrConflict},
		{"two independent items as one plan", pa, func(in *model.ApplyIntent) {
			in.Plan.Kind, in.Plan.Members = model.PlanGroup, units(one(u0), one(u1))
		}, model.ErrConflict},
		{"guard part of another capture", pa, func(in *model.ApplyIntent) { in.Guard.Parts[0].ProbeSHA256 = other }, model.ErrStale},
		{"work fences missing", pa, func(in *model.ApplyIntent) { in.WorkFences = nil }, model.ErrInvalid},
		{"work fences of another output", pa, func(in *model.ApplyIntent) { in.WorkFences[0].WorkKey = other }, model.ErrInvalid},
		{"unknown job", pa, func(in *model.ApplyIntent) { in.JobID = "no-such-job" }, model.ErrNotFound},
		{"plan of another principal", pa, func(in *model.ApplyIntent) { in.Plan.Principal = "pb" }, nil},
		{"plan of another space", pa, func(in *model.ApplyIntent) { in.Plan.SpaceID = "b" }, nil},
		{"foreign principal", pb, func(in *model.ApplyIntent) {}, model.ErrDenied},
		{"invalid plan", pa, func(in *model.ApplyIntent) { in.Plan.Version = "apply-plan/0" }, model.ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := w.intent(w.plan(one(u0)))
			in.Plan.Outputs = append([]model.PlanOutput(nil), in.Plan.Outputs...)
			in.Plan.Members = append([]model.PlanMember(nil), in.Plan.Members...)
			in.Guard.Parts = append([]model.JobGuard(nil), in.Guard.Parts...)
			in.WorkFences = append([]model.WorkFence(nil), in.WorkFences...)
			c.mut(&in)
			_, err := a.s.RecordApplyIntent(a.ctx, c.auth, in)
			if err == nil {
				t.Fatal("a forged intent was accepted")
			}
			if c.is != nil && !errors.Is(err, c.is) {
				t.Fatalf("want %v, got %v", c.is, err)
			}
			a.wantSame(before, c.name)
		})
	}
}

func TestA01_PlanMembersMustBeOneUnitOfTheStoredMapping(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	pred, succ, solo := w.group("g1", "g2")[0], w.group("g1", "g2")[1], w.item("solo")
	w.mapAs("mapped", units([]model.PlanMember{pred, succ}, one(solo)))
	before := a.snap()
	// half of a group is not a unit
	_, err := a.record(w, w.plan(one(succ)))
	if err == nil {
		t.Fatal("half of a group accepted")
	}
	// a unit that merges a group and an item is not a unit either
	_, err = a.record(w, w.plan(units([]model.PlanMember{pred, succ}, one(solo))))
	if err == nil {
		t.Fatal("two units as one plan accepted")
	}
	a.wantSame(before, "non-unit plans")
	rec := a.mustRecord(w, w.plan([]model.PlanMember{pred, succ}))
	if rec.Kind != model.PlanGroup {
		t.Fatalf("kind %q", rec.Kind)
	}
	if n := a.count("SELECT count(*) FROM extraction_window_units WHERE work_key=?", w.we.WorkKey); n != 2 {
		t.Fatalf("a group and an item are two units, got %d", n)
	}
}

func TestA01_RetryAfterLostReplyReturnsTheSameRecord(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	p := w.plan(one(u0))
	a.s.faultAfterCommit = func(op string) error {
		if strings.Contains(op, "apply_intent") {
			return errBoom
		}
		return nil
	}
	if _, err := a.record(w, p); !errors.Is(err, errBoom) {
		t.Fatalf("lost reply: %v", err)
	}
	a.s.faultAfterCommit = nil
	rec, err := a.record(w, p)
	if err != nil || rec.ApplyID != model.ApplyID(p) {
		t.Fatalf("retry: %+v %v", rec, err)
	}
	if a.count("SELECT count(*) FROM extraction_applies") != 1 || a.count("SELECT count(*) FROM extraction_artifacts WHERE kind='apply_plan'") != 1 {
		t.Fatal("the retry duplicated rows")
	}
	// dispatch fences are audit: a retry from a later dispatch gets the original record back
	in := w.intent(p)
	in.WorkFences = []model.WorkFence{{WorkKey: w.we.WorkKey, Epoch: w.we.Epoch, ClaimSeq: int64(w.claim.Token) + 7}}
	again, err := a.s.RecordApplyIntent(a.ctx, pa, in)
	if err != nil || jsonOf(again) != jsonOf(rec) {
		t.Fatalf("audit fences changed the immutable record: %v\n%s\n%s", err, jsonOf(again), jsonOf(rec))
	}
}

// TestA01_PlanMembersBelongToStoredMapping_FinalFormat checks the membership against a real
// mapping_body/1 with a rejected item and an accepted-with-caveat item: only accepted members of
// the stored body are plannable, and the body read is authorized (AND deps).
func TestA01_PlanMembersBelongToStoredMapping_FinalFormat(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	ok := w.item("ok")
	body, err := model.EncodeMappingBody(model.MappingBody{Version: model.MappingBodyVersion, Outcome: model.MappingMapped,
		Members: []model.MappingMember{{Member: ok, Spans: []model.SpanRef{*ok.Write.Evidence[0].Span}}},
		Dispositions: []model.MappingDisposition{
			{LocalID: "bad", Rejected: true, Reason: model.ReasonEvidenceUnresolved, Cause: model.ReasonQuoteNotFound},
			{LocalID: "ok", Notes: []model.ReasonCode{model.ReasonTimeZoneUnknown}}}})
	if err != nil {
		t.Fatal(err)
	}
	rec := w.mapping("mapped", 2, 1, 1, body)
	rec.Counts = []model.ReasonCount{{Reason: model.ReasonEvidenceUnresolved, N: 1}, {Reason: model.ReasonTimeZoneUnknown, N: 1}}
	rec.EvidenceCauses = []model.ReasonCount{{Reason: model.ReasonQuoteNotFound, N: 1}}
	if err := a.s.RecordMapping(a.ctx, pa, rec, body, w.j.fence); err != nil {
		t.Fatalf("RecordMapping: %v", err)
	}
	before := a.snap()
	for name, m := range map[string]model.PlanMember{"rejected item": w.item("bad"), "invented item": w.item("nope")} {
		if _, err := a.record(w, w.plan(one(m))); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	changed := ok
	changed.Write.Statement = "changed"
	if _, err := a.record(w, w.plan(one(changed))); err == nil {
		t.Fatal("a modified member accepted")
	}
	a.wantSame(before, "non-members")
	a.mustRecord(w, w.plan(one(ok)))
	// a body that does not decode as mapping_body/1 is never a source of units
	w2 := a.win(2)
	m2 := w2.item("x")
	junk := []byte(`{"mapping":"legacy","members":[]}`)
	jr := w2.mapping("mapped", 1, 1, 0, junk)
	if err := a.s.RecordMapping(a.ctx, pa, jr, junk, w2.j.fence); err != nil {
		t.Fatal(err)
	}
	if _, err := a.record(w2, w2.plan(one(m2))); err == nil {
		t.Fatal("a plan over an undecodable mapping body was accepted")
	}
}

// ------------------------------------------------------------------ A02

func TestA02_RememberTxHonoursOptionsAndRollsBack(t *testing.T) {
	f := bfx(t)
	now := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	wm0 := allWatermarks(t, f.s)
	audits0 := f.count0("SELECT count(*) FROM audit_events")
	w1 := bw("", 0, "tx-1", model.StatusActive, span("a/e1", 0, 4))
	w2 := bw("", 0, "tx-2", model.StatusActive, span("a/e1", 0, 4))
	bad := bw("", 0, "tx-bad", model.StatusActive, span("a/nope", 0, 4))
	// a failing member rolls the whole transaction back: no nested commit
	err := f.s.txn(f.ctx, "apply_test", func(c querier) error {
		if _, err := f.s.rememberTx(f.ctx, c, owner, w1, rememberOpts{Now: now}); err != nil {
			return err
		}
		_, err := f.s.rememberTx(f.ctx, c, owner, bad, rememberOpts{Now: now})
		return err
	})
	if err == nil {
		t.Fatal("the bad member was accepted")
	}
	if f.count0("SELECT count(*) FROM belief_revisions") != 0 || f.count0("SELECT count(*) FROM request_receipts WHERE request_id='tx-1'") != 0 {
		t.Fatal("the first member survived the rollback")
	}
	var r1, r2 model.BeliefReceipt
	err = f.s.txn(f.ctx, "apply_test", func(c querier) error {
		var err error
		if r1, err = f.s.rememberTx(f.ctx, c, owner, w1, rememberOpts{Now: now}); err != nil {
			return err
		}
		r2, err = f.s.rememberTx(f.ctx, c, owner, w2, rememberOpts{Now: now})
		return err
	})
	if err != nil || r1.Ref.Revision != 1 || r2.Ref.Revision != 1 || r1.Ref.ID == r2.Ref.ID {
		t.Fatalf("rememberTx: %+v %+v %v", r1, r2, err)
	}
	if got := allWatermarks(t, f.s); got != wm0 {
		t.Fatalf("rememberTx without BumpMemoryWatermark moved the watermarks %v -> %v", wm0, got)
	}
	if f.count0("SELECT count(*) FROM audit_events") != audits0 {
		t.Fatal("rememberTx without Audit wrote an audit event")
	}
	if got := f.str("SELECT recorded_at FROM belief_revisions WHERE belief_id=?", r1.Ref.ID); got != now.Format(time.RFC3339Nano) {
		t.Fatalf("recorded_at %q, want the controlled clock", got)
	}
	// the public Remember sees the same receipt (same scheme, same digest) and bumps nothing on replay
	r, err := f.s.Remember(f.ctx, owner, w1)
	if err != nil || !r.Replayed || r.Ref != r1.Ref {
		t.Fatalf("Remember over a rememberTx write: %+v %v", r, err)
	}
	// and the options on: one write moves the memory watermark once and audits
	w3 := bw("", 0, "tx-3", model.StatusActive, span("a/e1", 0, 4))
	err = f.s.txn(f.ctx, "apply_test", func(c querier) error {
		_, err := f.s.rememberTx(f.ctx, c, owner, w3, rememberOpts{Now: now, BumpMemoryWatermark: true, Audit: true})
		return err
	})
	if err != nil || allWatermarks(t, f.s)[2] != wm0[2]+1 || f.count0("SELECT count(*) FROM audit_events") != audits0+1 {
		t.Fatalf("options on: %v %v", err, allWatermarks(t, f.s))
	}
}

// count0 is a count that tolerates a missing table (red phase) by reporting 0.
func (f *fx) count0(q string, args ...any) int {
	var n int
	if err := f.s.db.QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
		return 0
	}
	return n
}

func (f *fx) str(q string, args ...any) string {
	f.t.Helper()
	var v *string
	if err := f.s.db.QueryRowContext(f.ctx, q, args...).Scan(&v); err != nil || v == nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return *v
}

func TestA02_ApplyMembersAreRememberWrites(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	rec, res := a.commit(w, one(u0))
	if len(res.Receipts) != 1 || res.Outcome != model.OutcomeApplied || res.Replayed || res.Receipts[0].Key != u0.Key {
		t.Fatalf("result %+v", res)
	}
	ws, err := w.plan(one(u0)).Materialize()
	if err != nil || len(ws) != 1 {
		t.Fatal(err)
	}
	// the very same write through the public Remember replays the apply's receipt: identical bytes and digest
	r, err := a.s.Remember(a.ctx, pa, ws[0])
	if err != nil || !r.Replayed || r.Ref != res.Receipts[0].Ref {
		t.Fatalf("Remember over the apply write: %+v %v", r, err)
	}
	if a.str("SELECT scheme FROM request_receipts WHERE request_id=?", ws[0].RequestID) != model.DigestBeliefV1 {
		t.Fatal("apply receipts must use the belief_v1 scheme")
	}
	if a.beliefs() != 1 || a.applyState(rec.ApplyID) != model.ApplyCommitted {
		t.Fatal("one belief, committed marker")
	}
}

// ------------------------------------------------------------------ A03

func TestA03_StaleOrDeniedBeforeCommitWritesNothing(t *testing.T) {
	cases := []struct {
		name    string
		perturb func(a *afx)
		reason  model.ReasonCode
		other   model.ReasonCode // accepted alternative
		del     bool
	}{
		{"source edit", func(a *afx) {
			a.importConv("a", "chatgpt", "o1", "sc", "artS-r2", "a/n4", a.scEvents("n4 CHANGED"))
		}, model.ReasonGuardSourceChanged, model.ReasonGuardPathChanged, false},
		{"new correction", func(a *afx) { a.addCorrection("c-new", "a/n1") }, model.ReasonGuardCorrectionNew, "", false},
		{"revoked on the conversation", func(a *afx) { a.deny("sc") }, model.ReasonGuardSourceDenied, "", false},
		{"deleted after capture", func(a *afx) {
			if _, err := a.s.DeleteArtifact(a.ctx, owner, "artS"); err != nil {
				a.t.Fatal(err)
			}
		}, "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newAFX(t)
			w := a.win(0)
			u0 := w.item("m1")
			w.mapAs("mapped", one(u0))
			rec := a.mustRecord(w, w.plan(one(u0)))
			fe := a.claim(a.s, rec.ApplyID, "w1")
			c.perturb(a)
			before := a.snap()
			_, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
			a.allow()
			switch {
			case c.del:
				if err == nil {
					t.Fatal("an apply over a deleted source succeeded")
				}
			case err == nil || !errors.Is(err, model.ErrStale) || (model.ReasonOf(err) != c.reason && model.ReasonOf(err) != c.other):
				t.Fatalf("want stale %s, got %v", c.reason, err)
			}
			a.wantSame(before, "a stale apply")
			if a.beliefs() != 0 || a.applyState(rec.ApplyID) != model.ApplyIntended {
				t.Fatal("a refused apply must leave the intent intended and write no belief")
			}
		})
	}
}

// ------------------------------------------------------------------ A04

func TestA04_GroupRollsBackAndSingleItemKeepsCandidate(t *testing.T) {
	a := newAFX(t)
	a.addCorrection("c-seen", "a/n1") // seen at capture: the guard is current, but the overlap stays
	w := a.win(0)
	if len(w.ref.Guard.CorrectionsSeen) != 1 {
		t.Fatalf("fixture: corrections seen %v", w.ref.Guard.CorrectionsSeen)
	}
	g := w.group("p", "s")
	solo := w.item("solo")
	w.mapAs("mapped", units(g, one(solo)))
	// a group whose member cannot end in the planned status is rolled back as a whole
	rec := a.mustRecord(w, w.plan(g))
	fe := a.claim(a.s, rec.ApplyID, "w1")
	before := a.snap()
	_, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	wantApplyReason(t, err, model.ErrConflict, model.ReasonGroupOutcomeIncompatible, "group under an unacknowledged correction")
	a.wantSame(before, "a rolled back group")
	if a.beliefs() != 0 || a.applyState(rec.ApplyID) != model.ApplyIntended {
		t.Fatal("no hidden predecessor: nothing of the group may be written")
	}
	// the independent item keeps the ordinary candidate / forced-candidate behaviour
	rec2, res := a.commit(w, one(solo))
	if len(res.Receipts) != 1 || res.Receipts[0].Status != model.StatusCandidate || len(res.Receipts[0].ForcedCandidate) != 1 {
		t.Fatalf("single item receipt %+v", res.Receipts)
	}
	if a.applyState(rec2.ApplyID) != model.ApplyCommitted || a.beliefs() != 1 {
		t.Fatal("the item must commit as a candidate")
	}
}

// ------------------------------------------------------------------ A05 / R2

func TestA05_TakeoverChangesFenceAndLateWorkerIsFenced(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	rec := a.mustRecord(w, w.plan(one(u0)))
	fa := a.claim(a.s, rec.ApplyID, "A")
	if fa.ApplyID != rec.ApplyID || fa.ClaimSeq != 1 {
		t.Fatalf("first fence %+v", fa)
	}
	h2 := a.handle()
	if _, err := h2.ClaimApply(a.ctx, pa, rec.ApplyID, "B", time.Hour); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("a live lease must be busy, got %v", err)
	}
	a.expireClaim(rec.ApplyID)
	fb := a.claim(h2, rec.ApplyID, "B")
	if fb.ClaimSeq != 2 || fb.ApplyID != rec.ApplyID {
		t.Fatalf("takeover fence %+v", fb)
	}
	before := a.snap()
	// A is late: neither the apply nor an outcome
	_, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fa)
	wantApplyReason(t, err, model.ErrStale, model.ReasonApplyFenceLost, "late A apply")
	err = a.s.RecordApplyOutcome(a.ctx, pa, fa, model.ApplyOutcome{State: model.ApplyStaleState, Reason: model.ReasonGuardSourceChanged})
	wantApplyReason(t, err, model.ErrStale, model.ReasonApplyFenceLost, "late A outcome")
	a.wantSame(before, "the fenced worker")
	if a.applyState(rec.ApplyID) != model.ApplyIntended {
		t.Fatal("B's apply must still be intended")
	}
	res, err := h2.ApplyGuarded(a.ctx, pa, rec.ApplyID, fb)
	if err != nil || len(res.Receipts) != 1 || a.beliefs() != 1 {
		t.Fatalf("B apply: %+v %v", res, err)
	}
	// A is later still: nothing it reports can change a committed apply
	err = a.s.RecordApplyOutcome(a.ctx, pa, fa, model.ApplyOutcome{State: model.ApplyCommitUnknown})
	wantApplyReason(t, err, model.ErrStale, model.ReasonApplyFenceLost, "late A commit_unknown")
	err = h2.RecordApplyOutcome(a.ctx, pa, fb, model.ApplyOutcome{State: model.ApplyCommitUnknown})
	if err == nil {
		t.Fatal("even the owner may not downgrade a committed apply")
	}
	if a.applyState(rec.ApplyID) != model.ApplyCommitted || a.beliefs() != 1 {
		t.Fatal("committed was overwritten")
	}
}

func TestR2_OutcomeIsACASOnTheLiveClaim(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0, u1 := w.item("m1"), w.item("m2")
	w.mapAs("mapped", units(one(u0), one(u1)))
	rec := a.mustRecord(w, w.plan(one(u0)))
	rec2 := a.mustRecord(w, w.plan(one(u1)))
	stale := model.ApplyOutcome{State: model.ApplyStaleState, Reason: model.ReasonGuardSourceChanged}
	before := a.snap()
	// no claim yet: seq 0
	err := a.s.RecordApplyOutcome(a.ctx, pa, model.ApplyFence{ApplyID: rec.ApplyID, ClaimSeq: 0}, stale)
	wantApplyReason(t, err, model.ErrStale, model.ReasonApplyFenceLost, "seq 0 before any claim")
	// the fence of another apply
	f2 := a.claim(a.s, rec2.ApplyID, "w1")
	err = a.s.RecordApplyOutcome(a.ctx, pa, model.ApplyFence{ApplyID: rec.ApplyID, ClaimSeq: f2.ClaimSeq}, stale)
	wantApplyReason(t, err, model.ErrStale, model.ReasonApplyFenceLost, "fence of another apply")
	// expired but not yet taken over
	f1 := a.claim(a.s, rec.ApplyID, "w1")
	a.expireClaim(rec.ApplyID)
	err = a.s.RecordApplyOutcome(a.ctx, pa, f1, stale)
	wantApplyReason(t, err, model.ErrStale, model.ReasonApplyFenceLost, "expired claim")
	if a.applyState(rec.ApplyID) != model.ApplyIntended || a.applyState(rec2.ApplyID) != model.ApplyIntended {
		t.Fatal("a refused outcome moved the state")
	}
	_ = before
	// the owner of a live claim can report: commit_unknown keeps it retryable, stale is terminal
	f1 = a.claim(a.s, rec.ApplyID, "w2")
	if err := a.s.RecordApplyOutcome(a.ctx, pa, f1, model.ApplyOutcome{State: model.ApplyCommitUnknown, Reason: model.ReasonCommitUnknown}); err != nil {
		t.Fatalf("commit_unknown by the live owner: %v", err)
	}
	if a.applyState(rec.ApplyID) != model.ApplyCommitUnknown {
		t.Fatalf("state %s", a.applyState(rec.ApplyID))
	}
	if err := a.s.RecordApplyOutcome(a.ctx, pa, f1, stale); err != nil {
		t.Fatalf("stale by the live owner: %v", err)
	}
	if a.applyState(rec.ApplyID) != model.ApplyStaleState || a.str("SELECT reason FROM extraction_applies WHERE apply_id=?", rec.ApplyID) != string(model.ReasonGuardSourceChanged) {
		t.Fatal("stale was not recorded with its reason")
	}
	// a terminal apply stays terminal and cannot be applied
	_, err = a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, f1)
	wantApplyReason(t, err, model.ErrStale, model.ReasonGuardSourceChanged, "ApplyGuarded of a stale apply")
	if err := a.s.RecordApplyOutcome(a.ctx, pa, f1, model.ApplyOutcome{State: model.ApplyCommitUnknown}); err == nil {
		t.Fatal("a terminal apply must not move")
	}
}

func TestA05_ClaimStatesAndCommittedReplay(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0, u1 := w.item("m1"), w.item("m2")
	w.mapAs("mapped", units(one(u0), one(u1)))
	rec, res := a.commit(w, one(u0))
	// committed: the current fence, no lease taken, no claim bump
	a.expireClaim(rec.ApplyID)
	fe, err := a.s.ClaimApply(a.ctx, pa, rec.ApplyID, "reader", time.Hour)
	if err != nil || fe.ApplyID != rec.ApplyID || fe.ClaimSeq != 1 {
		t.Fatalf("claim of a committed apply: %+v %v", fe, err)
	}
	if a.str("SELECT claim_owner FROM extraction_applies WHERE apply_id=?", rec.ApplyID) == "reader" {
		t.Fatal("a committed claim must not take a lease")
	}
	// replay with an expired lease: same receipts, no writes
	before := a.snap()
	r2, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err != nil || !r2.Replayed || r2.Outcome != model.OutcomeApplied || len(r2.Receipts) != 1 || r2.Receipts[0].Ref != res.Receipts[0].Ref {
		t.Fatalf("replay: %+v %v", r2, err)
	}
	a.wantSame(before, "a replay")
	// revoked rights: the replay is refused
	a.deny("a/n1", "sc")
	_, err = a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	a.allow()
	if err == nil {
		t.Fatal("replay under revoked rights succeeded")
	}
	// states of the other unit: unknown, foreign principal, stale/rejected reasons
	rec2 := a.mustRecord(w, w.plan(one(u1)))
	if _, err := a.s.ClaimApply(a.ctx, pb, rec2.ApplyID, "x", time.Hour); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal: %v", err)
	}
	if _, err := a.s.ClaimApply(a.ctx, pa, "no-such-apply", "x", time.Hour); !errors.Is(err, model.ErrNotFound) && !errors.Is(err, model.ErrDenied) {
		t.Fatalf("unknown apply: %v", err)
	}
	if _, err := a.s.ClaimApply(a.ctx, pa, rec2.ApplyID, "x", 0); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("zero ttl: %v", err)
	}
	f2 := a.claim(a.s, rec2.ApplyID, "w1")
	if err := a.s.RecordApplyOutcome(a.ctx, pa, f2, model.ApplyOutcome{State: model.ApplyRejected, Reason: model.ReasonItemDenied}); err != nil {
		t.Fatal(err)
	}
	_, err = a.s.ClaimApply(a.ctx, pa, rec2.ApplyID, "w1", time.Hour)
	if err == nil || model.ReasonOf(err) != model.ReasonItemDenied {
		t.Fatalf("claim of a rejected apply must report the stored reason, got %v", err)
	}
}

// ------------------------------------------------------------------ A06

func TestA06_ValidEmptyWindowFirstInstall(t *testing.T) {
	a := newAFX(t)
	w := a.win(2)
	w.mapAs("empty", nil)
	rec := a.mustRecord(w, w.emptyPlan())
	if rec.Kind != model.PlanReplacement {
		t.Fatalf("kind %q", rec.Kind)
	}
	if n := a.count("SELECT count(*) FROM extraction_window_units WHERE work_key=? AND state='planned'", w.we.WorkKey); n != 1 {
		t.Fatalf("an empty window is one planned unit, got %d", n)
	}
	fe := a.claim(a.s, rec.ApplyID, "w1")
	res, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err != nil || res.Outcome != model.OutcomeEmptyApplied || len(res.Receipts) != 0 {
		t.Fatalf("empty apply: %+v %v", res, err)
	}
	if a.beliefs() != 0 || a.count("SELECT count(*) FROM extraction_owned") != 0 {
		t.Fatal("an empty window writes no belief and owns nothing")
	}
	if a.str("SELECT outcome FROM extraction_applies WHERE apply_id=?", rec.ApplyID) != model.OutcomeEmptyApplied || a.applyState(rec.ApplyID) != model.ApplyCommitted {
		t.Fatal("explicit empty_applied marker")
	}
	wi, err := a.s.LoadWindowInstall(a.ctx, pa, w.we)
	if err != nil || !wi.Complete || wi.Outcome != model.OutcomeEmptyApplied || wi.Install != model.InstallActive || len(wi.Units) != 1 || wi.Units[0].State != "committed" || wi.Units[0].ApplyID != rec.ApplyID {
		t.Fatalf("window install %+v %v", wi, err)
	}
	// lineage moved transactionally even for the empty window; the version is not compared
	if a.count("SELECT ownership_version FROM extraction_lineage WHERE conversation_id='sc'") != 1 {
		t.Fatal("lineage version after the first install")
	}
	if st, _ := a.workState(w.we); st != model.WorkEmptyApplied {
		t.Fatalf("work state %s", st)
	}
	// replay of the empty marker
	r2, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err != nil || !r2.Replayed || r2.Outcome != model.OutcomeEmptyApplied {
		t.Fatalf("empty replay %+v %v", r2, err)
	}
}

func TestA06_AllRejectedIsAHole(t *testing.T) {
	a := newAFX(t)
	w := a.win(2)
	w.mapAs("all_rejected", nil)
	before := a.snap()
	_, err := a.record(w, w.emptyPlan())
	wantApplyReason(t, err, model.ErrConflict, model.ReasonAllItemsRejected, "all_rejected as an empty window")
	a.wantSame(before, "all_rejected")
}

func TestA06_PartialWindowResumesOnlyItsOwnUnits(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	g := w.group("p", "s")
	i1, i2 := w.item("m1"), w.item("m2")
	w.mapAs("mapped", units(one(i1), g, one(i2)))
	r1, _ := a.commit(w, one(i1))
	wi, _ := a.s.LoadWindowInstall(a.ctx, pa, w.we)
	if wi.Complete || wi.Install == model.InstallActive || wi.Outcome != "" || len(wi.Units) != 3 {
		t.Fatalf("a partial installation is neither active nor applied: %+v", wi)
	}
	if st, _ := a.workState(w.we); st == model.WorkApplied {
		t.Fatal("work must not be applied while a unit is missing")
	}
	// the last unit commits before the group: still incomplete (not by counting receipts)
	a.commit(w, one(i2))
	if wi, _ = a.s.LoadWindowInstall(a.ctx, pa, w.we); wi.Complete {
		t.Fatalf("window complete with the group missing: %+v", wi)
	}
	// crash while committing the last unit: rolled back, the retry finishes the same unit
	rg := a.mustRecord(w, w.plan(g))
	fe := a.claim(a.s, rg.ApplyID, "w1")
	a.s.faultBeforeCommit = func(op string) error {
		if strings.Contains(op, "apply_guarded") {
			return errBoom
		}
		return nil
	}
	before := a.snap()
	if _, err := a.s.ApplyGuarded(a.ctx, pa, rg.ApplyID, fe); !errors.Is(err, errBoom) {
		t.Fatalf("crash: %v", err)
	}
	a.s.faultBeforeCommit = nil
	a.wantSame(before, "a crash before commit")
	if _, err := a.s.ApplyGuarded(a.ctx, pa, rg.ApplyID, fe); err != nil {
		t.Fatal(err)
	}
	wi, _ = a.s.LoadWindowInstall(a.ctx, pa, w.we)
	if !wi.Complete || wi.Outcome != model.OutcomeApplied || wi.Install != model.InstallActive {
		t.Fatalf("complete after the last unit: %+v", wi)
	}
	if a.beliefs() != 4 || a.applyState(r1.ApplyID) != model.ApplyCommitted {
		t.Fatalf("beliefs %d", a.beliefs())
	}
	if st, _ := a.workState(w.we); st != model.WorkApplied {
		t.Fatalf("work state %s", st)
	}
}

// ------------------------------------------------------------------ A07

func TestA07_LostReplyReplayReadsTheSameReceipt(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	rec := a.mustRecord(w, w.plan(one(u0)))
	fe := a.claim(a.s, rec.ApplyID, "w1")
	a.s.faultAfterCommit = func(op string) error {
		if strings.Contains(op, "apply_guarded") {
			return errBoom
		}
		return nil
	}
	if _, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe); !errors.Is(err, errBoom) {
		t.Fatalf("lost reply: %v", err)
	}
	a.s.faultAfterCommit = nil
	ref := a.str("SELECT receipt FROM request_receipts WHERE request_id LIKE 'xa2:%'")
	a.reopen()
	fe2, err := a.s.ClaimApply(a.ctx, pa, rec.ApplyID, "w2", time.Hour)
	if err != nil {
		t.Fatalf("claim after reopen: %v", err)
	}
	before := a.snap()
	res, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe2)
	if err != nil || !res.Replayed || len(res.Receipts) != 1 {
		t.Fatalf("replay: %+v %v", res, err)
	}
	a.wantSame(before, "the replay")
	if a.str("SELECT receipt FROM request_receipts WHERE request_id LIKE 'xa2:%'") != ref || a.beliefs() != 1 {
		t.Fatal("the replay must read the same receipt and create no duplicate belief")
	}
	if got := fmt.Sprintf("%s@%d", res.Receipts[0].Ref.ID, res.Receipts[0].Ref.Revision); !strings.Contains(ref, res.Receipts[0].Ref.ID) {
		t.Fatalf("receipt %s vs stored %s", got, ref)
	}
}

func TestA07_CrashBeforeCommitLeavesNothing(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	rec := a.mustRecord(w, w.plan(one(u0)))
	fe := a.claim(a.s, rec.ApplyID, "w1")
	before := a.snap()
	a.s.faultBeforeCommit = func(op string) error {
		if strings.Contains(op, "apply_guarded") {
			return errBoom
		}
		return nil
	}
	if _, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe); !errors.Is(err, errBoom) {
		t.Fatalf("crash: %v", err)
	}
	a.s.faultBeforeCommit = nil
	a.wantSame(before, "a crash before commit")
	if a.beliefs() != 0 || a.applyState(rec.ApplyID) != model.ApplyIntended {
		t.Fatal("nothing may survive")
	}
	res, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err != nil || res.Replayed || a.beliefs() != 1 {
		t.Fatalf("retry: %+v %v", res, err)
	}
}

func TestA07_PartialLinkageIsApplyPartial(t *testing.T) {
	mk := func(t *testing.T, empty bool) (*afx, *awin, model.ApplyRecord, model.ApplyFence) {
		a := newAFX(t)
		w := a.win(0)
		var rec model.ApplyRecord
		if empty {
			w.mapAs("empty", nil)
			rec, _ = a.commit(w, nil)
		} else {
			u0 := w.item("m1")
			w.mapAs("mapped", one(u0))
			rec, _ = a.commit(w, one(u0))
		}
		fe, err := a.s.ClaimApply(a.ctx, pa, rec.ApplyID, "w2", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return a, w, rec, fe
	}
	cases := []struct {
		name   string
		empty  bool
		break_ func(a *afx, w *awin, rec model.ApplyRecord)
	}{
		{"receipt missing", false, func(a *afx, w *awin, rec model.ApplyRecord) {
			a.exec("DELETE FROM request_receipts WHERE request_id LIKE 'xa2:%'")
		}},
		{"owned row missing", false, func(a *afx, w *awin, rec model.ApplyRecord) {
			a.exec("DELETE FROM extraction_owned WHERE apply_id=?", rec.ApplyID)
		}},
		{"receipt digest differs", false, func(a *afx, w *awin, rec model.ApplyRecord) {
			a.exec("UPDATE request_receipts SET digest=? WHERE request_id LIKE 'xa2:%'", strings.Repeat("0", 64))
		}},
		{"empty marker without installation", true, func(a *afx, w *awin, rec model.ApplyRecord) {
			a.exec("DELETE FROM extraction_window_install WHERE work_key=?", w.we.WorkKey)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, w, rec, fe := mk(t, c.empty)
			c.break_(a, w, rec)
			before := a.snap()
			_, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
			if err == nil || model.ReasonOf(err) != model.ReasonApplyPartial && model.ReasonOf(err) != model.ReasonRequestConflict {
				t.Fatalf("want apply_partial, got %v (%q)", err, model.ReasonOf(err))
			}
			if !errors.Is(err, model.ErrConflict) {
				t.Fatalf("want a conflict class, got %v", err)
			}
			a.wantSame(before, "a broken committed linkage (no filling in)")
		})
	}
	t.Run("receipts without a marker", func(t *testing.T) {
		a := newAFX(t)
		w := a.win(0)
		u0 := w.item("m1")
		w.mapAs("mapped", one(u0))
		p := w.plan(one(u0))
		rec := a.mustRecord(w, p)
		fe := a.claim(a.s, rec.ApplyID, "w1")
		ws, _ := p.Materialize()
		if _, err := a.s.Remember(a.ctx, pa, ws[0]); err != nil { // the receipt appears out of band
			t.Fatal(err)
		}
		before := a.snap()
		_, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
		wantApplyReason(t, err, model.ErrConflict, model.ReasonApplyPartial, "receipt without marker")
		a.wantSame(before, "receipts without a marker")
		if a.applyState(rec.ApplyID) != model.ApplyIntended {
			t.Fatal("no marker may be created over a foreign receipt")
		}
	})
}

func TestA07_CommittedReplayDetectsDeletedSourceAndRevoke(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	rec, _ := a.commit(w, one(u0))
	fe, _ := a.s.ClaimApply(a.ctx, pa, rec.ApplyID, "w2", time.Hour)
	if _, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe); err != nil {
		t.Fatalf("baseline replay: %v", err)
	}
	// an ordinary source change without a revoke does not break the return of the earlier receipt
	a.importConv("a", "chatgpt", "o1", "sc", "artS-r2", "a/n4", a.scEvents("n4 CHANGED"))
	if r, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe); err != nil || !r.Replayed {
		t.Fatalf("replay after a source change: %+v %v", r, err)
	}
	// deleted source: the replay must say so, never "skip + Complete"
	for _, art := range []string{"artS", "artS-r2"} {
		a.s.DeleteArtifact(a.ctx, owner, art)
	}
	before := a.snap()
	_, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err == nil || (!errors.Is(err, model.ErrDeleted) && !errors.Is(err, model.ErrDenied)) {
		t.Fatalf("replay over a deleted source: %v", err)
	}
	a.wantSame(before, "a refused replay")
	got, gp, err := a.s.LoadApply(a.ctx, pa, rec.ApplyID)
	if !errors.Is(err, model.ErrDeleted) || got.ApplyID != rec.ApplyID || got.PlanSHA256 != rec.PlanSHA256 || len(gp.Members) != 0 {
		t.Fatalf("LoadApply after deletion: %+v plan members %d err %v", got, len(gp.Members), err)
	}
}

// ------------------------------------------------------------------ A08

func TestA08_SolExampleTwoUnitsAndSecondWindowNeverStale(t *testing.T) {
	a := newAFX(t)
	w1 := a.win(1)
	m1, m2 := w1.item("m1"), w1.item("m2")
	w1.mapAs("mapped", units(one(m1), one(m2)))
	w2 := a.win(3)
	m3 := w2.item("m3")
	w2.mapAs("mapped", one(m3))
	// intents for everything first (the pinned guard of none of them knows about the others)
	r1 := a.mustRecord(w1, w1.plan(one(m1)))
	r2 := a.mustRecord(w1, w1.plan(one(m2)))
	r3 := a.mustRecord(w2, w2.plan(one(m3)))
	for i, r := range []model.ApplyRecord{r1, r2, r3} {
		fe := a.claim(a.s, r.ApplyID, "w1")
		res, err := a.s.ApplyGuarded(a.ctx, pa, r.ApplyID, fe)
		if err != nil || len(res.Receipts) != 1 {
			t.Fatalf("apply %d must not be stale after its siblings: %+v %v", i+1, res, err)
		}
		if got := a.count("SELECT ownership_version FROM extraction_lineage WHERE conversation_id='sc'"); got != i+1 {
			t.Fatalf("lineage version %d after apply %d", got, i+1)
		}
	}
	wi, _ := a.s.LoadWindowInstall(a.ctx, pa, w1.we)
	if !wi.Complete || wi.Outcome != model.OutcomeApplied {
		t.Fatalf("window 1 %+v", wi)
	}
	if a.beliefs() != 3 || a.count("SELECT count(*) FROM extraction_owned") != 3 {
		t.Fatal("three members, three owned rows")
	}
	if a.count("SELECT count(*) FROM extraction_lineage") != 1 {
		t.Fatal("one lineage per conversation")
	}
	// the duplicate member under another apply is a schema-level impossibility too
	if _, err := a.s.db.ExecContext(a.ctx, `INSERT INTO extraction_owned(apply_id,work_key,epoch,member_unique,member_key_json,ref_id,ref_revision,evidence_json)
 VALUES('other',?,?,?,'{}','x',1,'[]')`, w1.we.WorkKey, w1.we.Epoch, "write:m1"); err == nil {
		t.Fatal("UNIQUE(work_key, epoch, member_unique) is missing")
	}
}

func TestA08_AppliedManifestAdvancesOnlyWhenEveryWindowIsComplete(t *testing.T) {
	a := newAFX(t)
	j := a.j
	if _, err := a.s.RecordObserved(a.ctx, pa, j.cr.M, j.cr.Obs.Seq); err != nil {
		t.Fatalf("RecordObserved: %v", err)
	}
	prog := func() model.ConversationProgress {
		p, err := a.s.Progress(a.ctx, pa, "a", "sc")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	n := len(j.cr.Windows)
	wins := make([]*awin, n)
	for i := range wins {
		wins[i] = a.win(i)
		wins[i].mapAs("empty", nil)
	}
	// window 1 stays a hole while every other window succeeds, early and late ones alike
	for i, w := range wins {
		if i == 1 {
			continue
		}
		a.commit(w, nil)
		if p := prog(); p.AppliedManifest != "" {
			t.Fatalf("applied_manifest advanced after window %d while window 1 is still a hole", i)
		}
	}
	a.commit(wins[1], nil) // the hole closes last: then, and only then, the manifest advances
	p := prog()
	if p.AppliedManifest != j.cr.M.SourceDigest || p.AppliedManifest != p.ObservedManifest {
		t.Fatalf("applied_manifest %q, want %q", p.AppliedManifest, j.cr.M.SourceDigest)
	}
	for _, wp := range p.Windows {
		if !wp.Resolved() {
			t.Fatalf("window %s is not resolved: %+v", wp.WorkKey, wp)
		}
	}
}

// ------------------------------------------------------------------ A09

func TestA09_PlanArtifactDependenciesAndDeletion(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	rec := a.mustRecord(w, w.plan(one(u0)))
	root := model.ArtifactRoot{Kind: "apply", ID: rec.ApplyID}
	if _, err := a.s.ReadArtifact(a.ctx, pb, rec.PlanArtifact, root); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal with the right root: %v", err)
	}
	if _, err := a.s.ReadArtifact(a.ctx, pa, rec.PlanArtifact, model.ArtifactRoot{Kind: "apply", ID: "someone-elses"}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("a bare sha with a foreign root: %v", err)
	}
	if _, err := a.s.ReadArtifact(a.ctx, pa, rec.PlanArtifact, model.EpochRoot(w.we)); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("the plan is readable only through its apply root: %v", err)
	}
	a.reopen()
	if body, err := a.s.ReadArtifact(a.ctx, pa, rec.PlanArtifact, root); err != nil || len(body) == 0 {
		t.Fatalf("read after reopen: %v", err)
	}
	// deleting ONE of the source events the plan depends on tombstones the body, keeps the hashes
	if _, err := a.s.DeleteArtifact(a.ctx, owner, "artS"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.ReadArtifact(a.ctx, pa, rec.PlanArtifact, root); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("deleted dependency: %v", err)
	}
	got, gp, err := a.s.LoadApply(a.ctx, pa, rec.ApplyID)
	if !errors.Is(err, model.ErrDeleted) || got.ApplyID != rec.ApplyID || got.PlanSHA256 != rec.PlanSHA256 || got.GuardSHA256 != rec.GuardSHA256 || len(gp.Members) != 0 {
		t.Fatalf("hash-only audit: %+v %v", got, err)
	}
	if a.str("SELECT state FROM extraction_artifacts WHERE kind='apply_plan'") != "tombstoned" || a.count("SELECT count(*) FROM extraction_artifacts WHERE kind='apply_plan' AND body IS NOT NULL") != 0 {
		t.Fatal("the plan body must be tombstoned")
	}
}

func TestA09_Migration009(t *testing.T) {
	if migrations.Version != 9 || len(migrations.Ordered) != 9 {
		t.Fatalf("version %d, %d migrations: 009 must be registered", migrations.Version, len(migrations.Ordered))
	}
	f := newPFX(t)
	if v := f.count("PRAGMA user_version"); v != 9 {
		t.Fatalf("user_version %d", v)
	}
	for _, tbl := range []string{"extraction_applies", "extraction_window_units", "extraction_owned", "extraction_window_install", "extraction_lineage"} {
		if f.count("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", tbl) != 1 {
			t.Fatalf("table %s is missing", tbl)
		}
	}
	// 008 and earlier are untouched: a store at version 8 upgrades in place
	f.exec("DROP TABLE extraction_applies")
	f.exec("DROP TABLE extraction_window_units")
	f.exec("DROP TABLE extraction_owned")
	f.exec("DROP TABLE extraction_window_install")
	f.exec("DROP TABLE extraction_lineage")
	f.exec("PRAGMA user_version = 8")
	f.reopen()
	if v := f.count("PRAGMA user_version"); v != 9 || f.count("SELECT count(*) FROM extraction_lineage") != 0 {
		t.Fatalf("upgrade from 8: version %d", v)
	}
}

// ------------------------------------------------------------------ A10 / R1

func TestA10_StaticRefusalsInTheStorage(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	before := a.snap()
	retire := model.PlanRetire{Ref: model.MemoryRef{Kind: model.RefBelief, ID: "bel_x", Revision: 1}, ExpectedRevision: 1}
	retire.Key = model.MemberKey{WorkKey: w.we.WorkKey, Epoch: w.we.Epoch, Kind: model.MemberRetire, Local: model.RetireLocal(retire.Ref)}
	mkRepl := func(mut func(p *model.ApplyPlan, g *model.SetGuard)) (model.ApplyPlan, model.ApplyGuard) {
		p := w.emptyPlan()
		g := w.guard(p).Set
		mut(&p, &g)
		p.SetID = model.ComputeSetID(p.Outputs, p.Retire, p.Uninstall...)
		g.SetID, g.OwnershipVersion = p.SetID, p.OwnershipVersion
		return p, model.ApplyGuard{Parts: []model.JobGuard{w.ref.Guard}, Set: g}
	}
	cases := map[string]func(p *model.ApplyPlan, g *model.SetGuard){
		"replacement with a retire entry (hidden by an empty-looking plan)": func(p *model.ApplyPlan, g *model.SetGuard) {
			p.Retire = []model.PlanRetire{retire}
			g.Retire = []model.OwnedCAS{{Ref: retire.Ref, ExpectedRevision: 1}}
		},
		"replacement with an ownership version": func(p *model.ApplyPlan, g *model.SetGuard) { p.OwnershipVersion = 3 },
		"replacement carrying members":          func(p *model.ApplyPlan, g *model.SetGuard) { p.Members = one(u0) },
		"replacement with an uninstall": func(p *model.ApplyPlan, g *model.SetGuard) {
			cfg := strings.Repeat("a", 64)
			un := model.PlanUninstall{ConversationID: "sc", WindowKey: "wk-old", ConfigID: cfg}
			un.WorkKey = model.WorkKey("a", pa.Principal, "sc", model.WindowKey(un.WindowKey), cfg)
			un.Epoch = 1
			p.Uninstall = []model.PlanUninstall{un}
			g.Uninstall = []model.WorkEpoch{{WorkKey: un.WorkKey, Epoch: 1}}
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			p, g := mkRepl(mut)
			in := model.ApplyIntent{JobID: w.j.rec.ID, Plan: p, Guard: g, WorkFences: w.intent(p).WorkFences}
			_, err := a.s.RecordApplyIntent(a.ctx, pa, in)
			wantApplyReason(t, err, model.ErrConflict, model.ReasonHeldPolicyDisabled, name)
			a.wantSame(before, name)
		})
	}
}

func TestA10_OutcomeCannotCreateACommit(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	u0 := w.item("m1")
	w.mapAs("mapped", one(u0))
	rec := a.mustRecord(w, w.plan(one(u0)))
	fe := a.claim(a.s, rec.ApplyID, "w1")
	before := a.snap()
	for _, o := range []model.ApplyOutcome{
		{State: model.ApplyCommitted, Outcome: model.OutcomeApplied},
		{State: model.ApplyCommitted, Outcome: model.OutcomeEmptyApplied},
		{State: model.ApplyIntended, Outcome: model.OutcomeApplied},
		{Outcome: model.OutcomeEmptyApplied},
	} {
		if err := a.s.RecordApplyOutcome(a.ctx, pa, fe, o); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("%+v: want ErrConflict, got %v", o, err)
		}
	}
	a.wantSame(before, "outcome-only commits")
	if a.applyState(rec.ApplyID) != model.ApplyIntended || a.str("SELECT outcome FROM extraction_applies WHERE apply_id=?", rec.ApplyID) != "" {
		t.Fatal("a committed marker appeared without a storage commit")
	}
	// after the real commit the same call is pure verification
	if _, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe); err != nil {
		t.Fatal(err)
	}
	if err := a.s.RecordApplyOutcome(a.ctx, pa, fe, model.ApplyOutcome{State: model.ApplyCommitted, Outcome: model.OutcomeApplied}); err != nil {
		t.Fatalf("verification of an existing marker: %v", err)
	}
	if err := a.s.RecordApplyOutcome(a.ctx, pa, fe, model.ApplyOutcome{State: model.ApplyCommitted, Outcome: model.OutcomeEmptyApplied}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("a wrong outcome class is not verified: %v", err)
	}
}

// otherJob is a second configuration over the same conversation: a different segment_bytes gives
// all-new WindowKeys, but the SourceDigest stays (segmentation is not part of it).
func (a *afx) otherJob(seg int) *pjob {
	a.t.Helper()
	cr := a.cutWindows(pa, "a", "sc", seg)
	cfg := stageConfig(cr.M.TimeBindingSHA256, seg)
	a.n++
	spec := model.JobSpec{SpaceID: "a", Principal: pa.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: []string{"sc"}, LedgerID: fmt.Sprintf("pledger-b%d", a.n), Budget: subBudget(100, 3)}
	rec, err := a.s.CreateJob(a.ctx, pa, spec)
	if err != nil {
		a.t.Fatal(err)
	}
	j := &pjob{f: a.pfx, cr: cr, cfg: cfg, rec: rec}
	if j.fence, err = a.s.AcquireProcessingLease(a.ctx, pa, rec.ID, "B", time.Hour); err != nil {
		a.t.Fatal(err)
	}
	if cr.M.SourceDigest != a.j.cr.M.SourceDigest || cfg.ID() == a.j.cfg.ID() {
		a.t.Fatal("fixture: the second configuration must keep the source digest and change the config id")
	}
	return j
}

func TestR1_OtherConfigInstalledRefusesTheWholeConversation(t *testing.T) {
	setups := map[string]func(a *afx){
		"installed A": func(a *afx) {
			w := a.win(1)
			m := w.item("m1")
			w.mapAs("mapped", one(m))
			a.commit(w, one(m))
		},
		"empty A": func(a *afx) {
			w := a.win(1)
			w.mapAs("empty", nil)
			a.commit(w, nil)
		},
		"partial A": func(a *afx) {
			w := a.win(1)
			m1, m2 := w.item("m1"), w.item("m2")
			w.mapAs("mapped", units(one(m1), one(m2)))
			a.commit(w, one(m1)) // m2 never applied: the installation is incomplete
		},
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			a := newAFX(t)
			setup(a)
			jb := a.otherJob(1100)
			for _, kind := range []string{"item", "empty"} {
				var w *awin
				var p model.ApplyPlan
				if kind == "item" {
					w = a.winOf(jb, 0)
					m := w.item("b1")
					w.mapAs("mapped", one(m))
					p = w.plan(one(m))
				} else {
					w = a.winOf(jb, 1)
					w.mapAs("empty", nil)
					p = w.emptyPlan()
				}
				before := a.snap()
				_, err := a.record(w, p)
				wantApplyReason(t, err, model.ErrConflict, model.ReasonHeldPolicyDisabled, name+"/"+kind+" under config B")
				a.wantSame(before, name+"/"+kind)
			}
		})
	}
	// the incomplete installation of A continues with its own stored units, B stays refused
	a := newAFX(t)
	w := a.win(1)
	m1, m2 := w.item("m1"), w.item("m2")
	w.mapAs("mapped", units(one(m1), one(m2)))
	a.commit(w, one(m1))
	jb := a.otherJob(1100)
	wb := a.winOf(jb, 0)
	mb := wb.item("b1")
	wb.mapAs("mapped", one(mb))
	if _, err := a.record(wb, wb.plan(one(mb))); model.ReasonOf(err) != model.ReasonHeldPolicyDisabled {
		t.Fatalf("B: %v", err)
	}
	a.commit(w, one(m2))
	if wi, _ := a.s.LoadWindowInstall(a.ctx, pa, w.we); !wi.Complete {
		t.Fatalf("A could not finish its own window: %+v", wi)
	}
}

func TestR1_NewEpochOfAnInstalledWindowIsRefused(t *testing.T) {
	a := newAFX(t)
	w := a.win(1)
	m := w.item("m1")
	w.mapAs("mapped", one(m))
	a.commit(w, one(m))
	e2, err := a.s.NewEpoch(a.ctx, pa, w.we.WorkKey, model.ReasonGuardSourceChanged, "")
	if err != nil || e2.Epoch != 2 {
		t.Fatalf("fixture NewEpoch: %+v %v", e2, err)
	}
	w2 := a.win(1) // same work, now epoch 2: full dispatch, mapping
	if w2.we.Epoch != 2 {
		t.Fatalf("fixture: epoch %d", w2.we.Epoch)
	}
	m2 := w2.item("m1")
	w2.mapAs("mapped", one(m2))
	before := a.snap()
	_, err = a.record(w2, w2.plan(one(m2)))
	wantApplyReason(t, err, model.ErrConflict, model.ReasonHeldPolicyDisabled, "second install of an installed window under a new epoch")
	a.wantSame(before, "new epoch")
	// the same for an empty window installed earlier
	w3 := a.win(2)
	w3.mapAs("empty", nil)
	a.commit(w3, nil)
	if _, err := a.s.NewEpoch(a.ctx, pa, w3.we.WorkKey, model.ReasonGuardSourceChanged, ""); err != nil {
		t.Fatal(err)
	}
	w4 := a.win(2)
	w4.mapAs("empty", nil)
	before = a.snap()
	_, err = a.record(w4, w4.emptyPlan())
	wantApplyReason(t, err, model.ErrConflict, model.ReasonHeldPolicyDisabled, "second empty install under a new epoch")
	a.wantSame(before, "new epoch of an empty window")
}

func TestR1_ChangedSourceDigestIsHeldPolicyDisabled(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	m := w.item("m1")
	w.mapAs("mapped", one(m))
	a.commit(w, one(m)) // first_source_digest = D1
	a.importConv("a", "chatgpt", "o1", "sc", "artS-r2", "a/n4", a.scEvents("n4 CHANGED"))
	cr2 := a.cutWindows(pa, "a", "sc", segBytes)
	if cr2.M.SourceDigest == a.j.cr.M.SourceDigest {
		t.Fatal("fixture: the source digest must change")
	}
	j2 := *a.j
	j2.cr = cr2
	last := len(cr2.Windows) - 1
	w2 := a.winOf(&j2, last)
	m2 := w2.item("late")
	w2.mapAs("mapped", one(m2))
	before := a.snap()
	_, err := a.record(w2, w2.plan(one(m2)))
	wantApplyReason(t, err, model.ErrConflict, model.ReasonHeldPolicyDisabled, "changed SourceDigest after the first install")
	a.wantSame(before, "changed source digest")
}
