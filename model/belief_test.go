package model

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func evSpan(ev string, part, start, end int) EvidenceRef {
	return EvidenceRef{Span: &SpanRef{EventID: ev, Revision: 1, PartIndex: part, Start: start, End: end}}
}

func evSpanRev(ev string, rev int64, part, start, end int) EvidenceRef {
	return EvidenceRef{Span: &SpanRef{EventID: ev, Revision: rev, PartIndex: part, Start: start, End: end}}
}

func evEvent(ev string) EvidenceRef { return EvidenceRef{Event: &SourceRef{EventID: ev, Revision: 1}} }

func goodWrite() BeliefWrite {
	return BeliefWrite{SpaceID: "personal", Statement: "owner likes tea", RecordKind: RecordPreference,
		Attribution: AttributionUser, Basis: BasisReported, Status: StatusActive,
		Evidence: []EvidenceRef{evSpan("e1", 0, 0, 5)}}
}

func bref(id string, rev int64) MemoryRef { return MemoryRef{Kind: RefBelief, ID: id, Revision: rev} }

func TestMemoryRefValidate(t *testing.T) {
	tests := []struct {
		name string
		r    MemoryRef
		ok   bool
	}{
		{"belief", bref("b", 3), true},
		{"correction rev 1", MemoryRef{Kind: RefCorrection, ID: "c", Revision: 1}, true},
		{"correction rev 2", MemoryRef{Kind: RefCorrection, ID: "c", Revision: 2}, false},
		{"unknown kind", MemoryRef{Kind: "summary", ID: "s", Revision: 1}, false},
		{"empty kind", MemoryRef{ID: "s", Revision: 1}, false},
		{"empty id", bref("", 1), false},
		{"zero revision", bref("b", 0), false},
		{"negative revision", bref("b", -1), false},
	}
	for _, tc := range tests {
		err := tc.r.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestScopeValidate(t *testing.T) {
	ents := make([]string, 65)
	for i := range ents {
		ents[i] = "e"
	}
	tests := []struct {
		name string
		s    Scope
		ok   bool
	}{
		{"zero is unknown, valid", Scope{}, true},
		{"global alone", Scope{Global: true}, true},
		{"entities", Scope{Entities: []string{"a", "b"}}, true},
		{"global with entities", Scope{Global: true, Entities: []string{"a"}}, false},
		{"64 entities", Scope{Entities: ents[:64]}, true},
		{"65 entities", Scope{Entities: ents}, false},
		{"empty entity", Scope{Entities: []string{""}}, false},
		{"note 1 KiB", Scope{Note: strings.Repeat("a", 1024)}, true},
		{"note over 1 KiB", Scope{Note: strings.Repeat("a", 1025)}, false},
	}
	for _, tc := range tests {
		if err := tc.s.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestBeliefWriteValidate(t *testing.T) {
	f := 0.5
	nan := math.NaN()
	inf := math.Inf(1)
	ninf := math.Inf(-1)
	neg := -0.1
	zero, one := 0.0, 1.0
	over := 1.5
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	refs := func(n int) []MemoryRef {
		out := make([]MemoryRef, n)
		for i := range out {
			out[i] = bref("p", int64(i+1))
		}
		return out
	}
	evs := func(n int) []EvidenceRef {
		out := make([]EvidenceRef, n)
		for i := range out {
			out[i] = evEvent("e")
		}
		return out
	}
	mut := func(f func(*BeliefWrite)) BeliefWrite { w := goodWrite(); f(&w); return w }
	tests := []struct {
		name string
		w    BeliefWrite
		ok   bool
	}{
		{"good", goodWrite(), true},
		{"empty space", mut(func(w *BeliefWrite) { w.SpaceID = "" }), false},
		// basis
		{"reported without evidence", mut(func(w *BeliefWrite) { w.Evidence = nil }), false},
		{"reported with premises only", mut(func(w *BeliefWrite) { w.Evidence = nil; w.Premises = refs(1) }), false},
		{"observed with evidence", mut(func(w *BeliefWrite) { w.Basis = BasisObserved }), true},
		{"observed without evidence", mut(func(w *BeliefWrite) { w.Basis = BasisObserved; w.Evidence = nil }), false},
		{"inferred with evidence", mut(func(w *BeliefWrite) { w.Basis = BasisInferred }), true},
		{"inferred with premises", mut(func(w *BeliefWrite) { w.Basis = BasisInferred; w.Evidence = nil; w.Premises = refs(1) }), true},
		{"inferred with nothing", mut(func(w *BeliefWrite) { w.Basis = BasisInferred; w.Evidence = nil }), false},
		{"unsupported with nothing", mut(func(w *BeliefWrite) { w.Basis = BasisUnsupported; w.Evidence = nil }), true},
		{"unclassified refused", mut(func(w *BeliefWrite) { w.Basis = BasisUnclassified }), false},
		{"unknown basis", mut(func(w *BeliefWrite) { w.Basis = "guess" }), false},
		{"empty basis", mut(func(w *BeliefWrite) { w.Basis = "" }), false},
		// scope
		{"global with entities", mut(func(w *BeliefWrite) { w.Scope = Scope{Global: true, Entities: []string{"x"}} }), false},
		{"global alone", mut(func(w *BeliefWrite) { w.Scope = Scope{Global: true} }), true},
		{"scope note too long", mut(func(w *BeliefWrite) { w.Scope = Scope{Note: strings.Repeat("a", 1025)} }), false},
		// attribution
		{"empty attribution accepted", mut(func(w *BeliefWrite) { w.Attribution = "" }), true},
		{"assistant attribution", mut(func(w *BeliefWrite) { w.Attribution = AttributionAssistant }), true},
		{"third_party", mut(func(w *BeliefWrite) { w.Attribution = AttributionThirdParty }), true},
		{"mixed", mut(func(w *BeliefWrite) { w.Attribution = AttributionMixed }), true},
		{"unknown value", mut(func(w *BeliefWrite) { w.Attribution = "robot" }), false},
		// statement
		{"empty statement", mut(func(w *BeliefWrite) { w.Statement = "" }), false},
		{"statement 64 KiB", mut(func(w *BeliefWrite) { w.Statement = strings.Repeat("a", 64<<10) }), true},
		{"statement over 64 KiB", mut(func(w *BeliefWrite) { w.Statement = strings.Repeat("a", 64<<10+1) }), false},
		{"statement invalid utf8", mut(func(w *BeliefWrite) { w.Statement = "\xff" }), false},
		{"lang ok", mut(func(w *BeliefWrite) { w.StatementLang = "ru-RU" }), true},
		{"lang bad", mut(func(w *BeliefWrite) { w.StatementLang = "ru RU" }), false},
		// kinds and status
		{"unknown record kind", mut(func(w *BeliefWrite) { w.RecordKind = "rumor" }), false},
		{"empty record kind", mut(func(w *BeliefWrite) { w.RecordKind = "" }), false},
		{"unknown status", mut(func(w *BeliefWrite) { w.Status = "maybe" }), false},
		// request id
		{"request id 256", mut(func(w *BeliefWrite) { w.RequestID = strings.Repeat("r", 256) }), true},
		{"request id 257", mut(func(w *BeliefWrite) { w.RequestID = strings.Repeat("r", 257) }), false},
		// counts
		{"evidence 64", mut(func(w *BeliefWrite) { w.Evidence = evs(64) }), true},
		{"evidence 65", mut(func(w *BeliefWrite) { w.Evidence = evs(65) }), false},
		{"evidence malformed", mut(func(w *BeliefWrite) { w.Evidence = []EvidenceRef{{}} }), false},
		{"premises 64", mut(func(w *BeliefWrite) { w.Premises = refs(64) }), true},
		{"premises 65", mut(func(w *BeliefWrite) { w.Premises = refs(65) }), false},
		{"supersedes 16", mut(func(w *BeliefWrite) { w.Supersedes = refs(16) }), true},
		{"supersedes 17", mut(func(w *BeliefWrite) { w.Supersedes = refs(17) }), false},
		{"home contexts 16", mut(func(w *BeliefWrite) { w.HomeContexts = strings.Split(strings.Repeat("c,", 16), ",")[:16] }), true},
		{"home contexts 17", mut(func(w *BeliefWrite) { w.HomeContexts = strings.Split(strings.Repeat("c,", 17), ",")[:17] }), false},
		{"empty home context", mut(func(w *BeliefWrite) { w.HomeContexts = []string{""} }), false},
		// reason, confidence, validity
		{"reason 4 KiB", mut(func(w *BeliefWrite) { w.Reason = strings.Repeat("a", 4096) }), true},
		{"reason over 4 KiB", mut(func(w *BeliefWrite) { w.Reason = strings.Repeat("a", 4097) }), false},
		{"confidence 0.5", mut(func(w *BeliefWrite) { w.Confidence = &f }), true},
		{"confidence above 1", mut(func(w *BeliefWrite) { w.Confidence = &over }), false},
		{"confidence NaN", mut(func(w *BeliefWrite) { w.Confidence = &nan }), false},
		{"confidence +Inf", mut(func(w *BeliefWrite) { w.Confidence = &inf }), false},
		{"confidence -Inf", mut(func(w *BeliefWrite) { w.Confidence = &ninf }), false},
		{"confidence negative", mut(func(w *BeliefWrite) { w.Confidence = &neg }), false},
		{"confidence 0", mut(func(w *BeliefWrite) { w.Confidence = &zero }), true},
		{"confidence 1", mut(func(w *BeliefWrite) { w.Confidence = &one }), true},
		{"valid from before until", mut(func(w *BeliefWrite) { w.ValidFrom, w.ValidUntil = &t0, &t1 }), true},
		{"valid from equals until", mut(func(w *BeliefWrite) { w.ValidFrom, w.ValidUntil = &t0, &t0 }), true},
		{"valid from after until", mut(func(w *BeliefWrite) { w.ValidFrom, w.ValidUntil = &t1, &t0 }), false},
		// premises and supersedes shape
		{"premise correction kind", mut(func(w *BeliefWrite) { w.Premises = []MemoryRef{{Kind: RefCorrection, ID: "c", Revision: 1}} }), false},
		{"premise zero revision", mut(func(w *BeliefWrite) { w.Premises = []MemoryRef{bref("p", 0)} }), false},
		{"premise self ref", mut(func(w *BeliefWrite) { w.ID, w.ExpectedRevision = "b1", 2; w.Premises = []MemoryRef{bref("b1", 1)} }), false},
		{"supersedes correction kind", mut(func(w *BeliefWrite) { w.Supersedes = []MemoryRef{{Kind: RefCorrection, ID: "c", Revision: 1}} }), false},
		{"supersedes self ref", mut(func(w *BeliefWrite) { w.ID, w.ExpectedRevision = "b1", 2; w.Supersedes = []MemoryRef{bref("b1", 1)} }), false},
		{"supersedes other", mut(func(w *BeliefWrite) { w.ID, w.ExpectedRevision = "b1", 2; w.Supersedes = []MemoryRef{bref("b0", 1)} }), true},
		// id / expected revision
		{"new with expected revision", mut(func(w *BeliefWrite) { w.ExpectedRevision = 1 }), false},
		{"existing without expected revision", mut(func(w *BeliefWrite) { w.ID = "b1" }), false},
		{"existing with expected revision", mut(func(w *BeliefWrite) { w.ID, w.ExpectedRevision = "b1", 4 }), true},
		{"negative expected revision", mut(func(w *BeliefWrite) { w.ID, w.ExpectedRevision = "b1", -1 }), false},
		{"new with negative expected revision", mut(func(w *BeliefWrite) { w.ExpectedRevision = -1 }), false},
		{"existing with zero expected revision", mut(func(w *BeliefWrite) { w.ID, w.ExpectedRevision = "b1", 0 }), false},
		// duplicates
		{"duplicate premises", mut(func(w *BeliefWrite) { w.Premises = []MemoryRef{bref("p", 1), bref("p", 1)} }), false},
		{"premises same id different revision", mut(func(w *BeliefWrite) { w.Premises = []MemoryRef{bref("p", 1), bref("p", 2)} }), true},
		{"duplicate supersedes", mut(func(w *BeliefWrite) { w.Supersedes = []MemoryRef{bref("p", 1), bref("p", 1)} }), false},
		{"duplicate acknowledges", mut(func(w *BeliefWrite) {
			c := MemoryRef{Kind: RefCorrection, ID: "c", Revision: 1}
			w.Acknowledges = []MemoryRef{c, c}
		}), false},
		// acknowledges
		{"acknowledges correction", mut(func(w *BeliefWrite) { w.Acknowledges = []MemoryRef{{Kind: RefCorrection, ID: "c", Revision: 1}} }), true},
		{"acknowledges belief", mut(func(w *BeliefWrite) { w.Acknowledges = []MemoryRef{bref("b", 1)} }), false},
	}
	for _, tc := range tests {
		err := tc.w.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestBeliefWriteValidateForRemember(t *testing.T) {
	mut := func(f func(*BeliefWrite)) BeliefWrite { w := goodWrite(); f(&w); return w }
	tests := []struct {
		name string
		w    BeliefWrite
		ok   bool
	}{
		{"request id set", mut(func(w *BeliefWrite) { w.RequestID = "r1" }), true},
		{"request id 256", mut(func(w *BeliefWrite) { w.RequestID = strings.Repeat("r", 256) }), true},
		{"request id 257", mut(func(w *BeliefWrite) { w.RequestID = strings.Repeat("r", 257) }), false},
		{"request id missing", goodWrite(), false},
		{"request id set but write invalid", mut(func(w *BeliefWrite) { w.RequestID = "r1"; w.Statement = "" }), false},
	}
	for _, tc := range tests {
		err := tc.w.ValidateForRemember()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
	if err := goodWrite().Validate(); err != nil {
		t.Fatalf("Validate must stay usable without a request id: %v", err)
	}
}

func TestDigestSchemes(t *testing.T) {
	if DigestLegacyMemoryV1 != "legacy_memory_v1" || DigestBeliefV1 != "belief_v1" || DigestReviseV1 != "revise_v1" {
		t.Fatal("digest scheme names")
	}
}

func TestFreshnessBudget(t *testing.T) {
	if n := (FreshnessBudget{}).Normalize().MaxNodes; n != 4096 {
		t.Fatalf("default: %d", n)
	}
	if n := (FreshnessBudget{MaxNodes: 7}).Normalize().MaxNodes; n != 7 {
		t.Fatalf("set value must be kept: %d", n)
	}
	tests := []struct {
		name string
		b    FreshnessBudget
		ok   bool
	}{
		{"zero is default", FreshnessBudget{}, true},
		{"one", FreshnessBudget{MaxNodes: 1}, true},
		{"maximum", FreshnessBudget{MaxNodes: MaxFreshnessNodes}, true},
		{"over maximum", FreshnessBudget{MaxNodes: MaxFreshnessNodes + 1}, false},
		{"negative", FreshnessBudget{MaxNodes: -1}, false},
	}
	for _, tc := range tests {
		err := tc.b.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
	if FreshnessUnverified != "unverified" || ReasonTraversalLimit != "traversal_limit" ||
		ReasonRootUnavailable != "root_unavailable" || ReasonDenied != "denied" {
		t.Fatal("freshness values")
	}
}

func TestMemoryCheckJSON(t *testing.T) {
	b, err := json.Marshal(MemoryCheck{Ref: bref("b", 2), Head: 3, Freshness: FreshnessUnverified, Reason: ReasonTraversalLimit})
	if err != nil || string(b) != `{"ref":{"kind":"belief","id":"b","revision":2},"head":3,"freshness":"unverified","reason":"traversal_limit"}` {
		t.Fatalf("%s %v", b, err)
	}
}

func TestBeliefBatchItemValidate(t *testing.T) {
	tests := []struct {
		name string
		i    BeliefBatchItem
		ok   bool
	}{
		{"belief present", BeliefBatchItem{Ref: bref("b", 1), Belief: &Belief{ID: "b", Revision: 1}}, true},
		{"oversized without belief", BeliefBatchItem{Ref: bref("b", 1), Oversized: true}, true},
		{"oversized with belief", BeliefBatchItem{Ref: bref("b", 1), Belief: &Belief{}, Oversized: true}, false},
		{"neither", BeliefBatchItem{Ref: bref("b", 1)}, false},
		{"bad ref", BeliefBatchItem{Ref: bref("", 1), Oversized: true}, false},
		{"correction ref", BeliefBatchItem{Ref: MemoryRef{Kind: RefCorrection, ID: "c", Revision: 1}, Oversized: true}, false},
	}
	for _, tc := range tests {
		err := tc.i.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestBeliefWriteNormalize(t *testing.T) {
	w := goodWrite()
	w.Attribution = ""
	if err := w.Validate(); err != nil || w.Attribution != "" {
		t.Fatalf("Validate must not mutate: %v %q", err, w.Attribution)
	}
	if n := w.Normalize(); n.Attribution != AttributionUnknown || w.Attribution != "" {
		t.Fatalf("normalize: %q (orig %q)", n.Attribution, w.Attribution)
	}
	w.Attribution = AttributionAssistant
	if w.Normalize().Attribution != AttributionAssistant {
		t.Fatal("normalize must keep a set attribution")
	}
}

func TestConflictError(t *testing.T) {
	var err error = &ConflictError{Current: bref("b", 7)}
	if !errors.Is(err, ErrConflict) {
		t.Fatal("must unwrap to ErrConflict")
	}
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Current.Revision != 7 {
		t.Fatal("errors.As lost the current head")
	}
	if err.Error() == "" {
		t.Fatal("empty message")
	}
}

func TestCorrectionRef(t *testing.T) {
	if got := (Correction{ID: "c1"}).Ref(); got != (MemoryRef{Kind: RefCorrection, ID: "c1", Revision: 1}) {
		t.Fatalf("%+v", got)
	}
}

func goodCorrection() CorrectionWrite {
	return CorrectionWrite{Targets: []MemoryRef{bref("b1", 2)}, Rejected: "owner hates tea", Outcome: OutcomeRetracted}
}

func TestCorrectionWriteValidate(t *testing.T) {
	mut := func(f func(*CorrectionWrite)) CorrectionWrite { c := goodCorrection(); f(&c); return c }
	anchors := func(n int) []EvidenceRef {
		out := make([]EvidenceRef, n)
		for i := range out {
			out[i] = evEvent("e")
		}
		return out
	}
	targets := func(n int) []MemoryRef {
		out := make([]MemoryRef, n)
		for i := range out {
			out[i] = bref("b", int64(i+1))
		}
		return out
	}
	tests := []struct {
		name string
		c    CorrectionWrite
		ok   bool
	}{
		{"good", goodCorrection(), true},
		{"64 targets", mut(func(c *CorrectionWrite) { c.Targets = targets(64) }), true},
		{"65 targets", mut(func(c *CorrectionWrite) { c.Targets = targets(65) }), false},
		{"no targets", mut(func(c *CorrectionWrite) { c.Targets = nil }), false},
		{"two targets", mut(func(c *CorrectionWrite) { c.Targets = []MemoryRef{bref("b1", 2), bref("b2", 1)} }), true},
		{"same belief other revision", mut(func(c *CorrectionWrite) { c.Targets = []MemoryRef{bref("b1", 2), bref("b1", 1)} }), true},
		{"duplicate target", mut(func(c *CorrectionWrite) { c.Targets = []MemoryRef{bref("b1", 2), bref("b1", 2)} }), false},
		{"correction as target", mut(func(c *CorrectionWrite) { c.Targets = []MemoryRef{{Kind: RefCorrection, ID: "c", Revision: 1}} }), false},
		{"zero revision target", mut(func(c *CorrectionWrite) { c.Targets = []MemoryRef{bref("b1", 0)} }), false},
		{"empty rejected", mut(func(c *CorrectionWrite) { c.Rejected = "" }), false},
		{"rejected 4 KiB", mut(func(c *CorrectionWrite) { c.Rejected = strings.Repeat("a", 4096) }), true},
		{"rejected over 4 KiB", mut(func(c *CorrectionWrite) { c.Rejected = strings.Repeat("a", 4097) }), false},
		{"unknown outcome", mut(func(c *CorrectionWrite) { c.Outcome = "forgotten" }), false},
		{"empty outcome", mut(func(c *CorrectionWrite) { c.Outcome = "" }), false},
		{"narrowed without scope", mut(func(c *CorrectionWrite) { c.Outcome = OutcomeNarrowed }), false},
		{"narrowed with scope", mut(func(c *CorrectionWrite) { c.Outcome = OutcomeNarrowed; c.Scope = &Scope{Entities: []string{"x"}} }), true},
		{"narrowed with bad scope", mut(func(c *CorrectionWrite) {
			c.Outcome = OutcomeNarrowed
			c.Scope = &Scope{Global: true, Entities: []string{"x"}}
		}), false},
		{"replaced", mut(func(c *CorrectionWrite) { c.Outcome = OutcomeReplaced }), true},
		{"uncertain", mut(func(c *CorrectionWrite) { c.Outcome = OutcomeUncertain }), true},
		{"no anchors", mut(func(c *CorrectionWrite) { c.Anchors = nil }), true},
		{"anchors 64", mut(func(c *CorrectionWrite) { c.Anchors = anchors(64) }), true},
		{"anchors 65", mut(func(c *CorrectionWrite) { c.Anchors = anchors(65) }), false},
		{"anchor malformed", mut(func(c *CorrectionWrite) { c.Anchors = []EvidenceRef{{}} }), false},
		{"reason over 4 KiB", mut(func(c *CorrectionWrite) { c.Reason = strings.Repeat("a", 4097) }), false},
	}
	for _, tc := range tests {
		err := tc.c.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func headWrite(target MemoryRef, status string, scope Scope) BeliefWrite {
	w := goodWrite()
	w.ID, w.ExpectedRevision, w.Status, w.Scope = target.ID, target.Revision, status, scope
	return w
}

func TestReviseRequestValidate(t *testing.T) {
	tgt := bref("b1", 2)
	narrow := Scope{Entities: []string{"x"}}
	req := func(outcome CorrectionOutcome, scope *Scope, ws ...BeliefWrite) ReviseRequest {
		c := goodCorrection()
		c.Outcome, c.Scope = outcome, scope
		return ReviseRequest{SpaceID: "personal", RequestID: "r1", Correction: c, Writes: ws}
	}
	replacement := goodWrite()
	replacement.Supersedes = []MemoryRef{tgt}
	otherSpace := headWrite(tgt, StatusRetracted, Scope{})
	otherSpace.SpaceID = "work"
	many := make([]BeliefWrite, 65)
	for i := range many {
		many[i] = goodWrite()
	}
	badWrite := headWrite(tgt, StatusRetracted, Scope{})
	badWrite.Statement = ""
	badCorr := req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{}))
	badCorr.Correction.Rejected = ""
	noReq := req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{}))
	noReq.RequestID = ""
	noSpace := req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{}))
	noSpace.SpaceID = ""
	nestedReq := headWrite(tgt, StatusRetracted, Scope{})
	nestedReq.RequestID = "inner"
	nestedNoSpace := headWrite(tgt, StatusRetracted, Scope{})
	nestedNoSpace.SpaceID = ""
	bigWrites := func(n int) []BeliefWrite {
		out := []BeliefWrite{headWrite(tgt, StatusRetracted, Scope{})}
		for i := 0; i < n; i++ {
			w := goodWrite()
			w.Statement = strings.Repeat("a", 64<<10)
			out = append(out, w)
		}
		return out
	}
	sixtyFour := append([]BeliefWrite{headWrite(tgt, StatusRetracted, Scope{})}, many[:63]...)
	sixtyFive := append([]BeliefWrite{headWrite(tgt, StatusRetracted, Scope{})}, many[:64]...)
	manyTargets := req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{}))
	for i := 0; i < 64; i++ {
		manyTargets.Correction.Targets = append(manyTargets.Correction.Targets, bref("t", int64(i+1)))
	}
	dupNewBeliefs := req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{}), goodWrite(), goodWrite())
	tests := []struct {
		name string
		r    ReviseRequest
		ok   bool
	}{
		{"retracted ok", req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{})), true},
		{"retracted wrong status", req(OutcomeRetracted, nil, headWrite(tgt, StatusActive, Scope{})), false},
		{"retracted no writes", req(OutcomeRetracted, nil), false},
		{"retracted wrong expected revision", req(OutcomeRetracted, nil, headWrite(bref("b1", 1), StatusRetracted, Scope{})), false},
		{"uncertain ok", req(OutcomeUncertain, nil, headWrite(tgt, StatusDisputed, Scope{})), true},
		{"uncertain wrong status", req(OutcomeUncertain, nil, headWrite(tgt, StatusRetracted, Scope{})), false},
		{"narrowed ok", req(OutcomeNarrowed, &narrow, headWrite(tgt, StatusActive, narrow)), true},
		{"narrowed scope differs", req(OutcomeNarrowed, &narrow, headWrite(tgt, StatusActive, Scope{Entities: []string{"y"}})), false},
		{"narrowed scope missing", req(OutcomeNarrowed, &narrow, headWrite(tgt, StatusActive, Scope{})), false},
		{"replaced ok", req(OutcomeReplaced, nil, headWrite(tgt, StatusSuperseded, Scope{}), replacement), true},
		{"replaced without superseding write", req(OutcomeReplaced, nil, headWrite(tgt, StatusSuperseded, Scope{})), false},
		{"replaced target not superseded", req(OutcomeReplaced, nil, headWrite(tgt, StatusActive, Scope{}), replacement), false},
		{"replaced supersedes other revision", req(OutcomeReplaced, nil, headWrite(tgt, StatusSuperseded, Scope{}), func() BeliefWrite {
			w := goodWrite()
			w.Supersedes = []MemoryRef{bref("b1", 1)}
			return w
		}()), false},
		{"two targets need two writes", func() ReviseRequest {
			r := req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{}))
			r.Correction.Targets = append(r.Correction.Targets, bref("b2", 1))
			return r
		}(), false},
		{"two writes same belief", req(OutcomeRetracted, nil, headWrite(tgt, StatusRetracted, Scope{}), headWrite(tgt, StatusRetracted, Scope{})), false},
		{"no request id", noReq, false},
		{"no space id", noSpace, false},
		{"invalid correction", badCorr, false},
		{"invalid write", req(OutcomeRetracted, nil, badWrite), false},
		{"write in another space", req(OutcomeRetracted, nil, otherSpace), false},
		{"65 writes", req(OutcomeRetracted, nil, many...), false},
		{"64 writes", req(OutcomeRetracted, nil, sixtyFour...), true},
		{"head plus 64 writes is 65", req(OutcomeRetracted, nil, sixtyFive...), false},
		{"nested request id", req(OutcomeRetracted, nil, nestedReq), false},
		{"nested empty space inherits outer", req(OutcomeRetracted, nil, nestedNoSpace), true},
		{"statements exactly within 1 MiB", req(OutcomeRetracted, nil, bigWrites(15)...), true},
		{"statements over 1 MiB", req(OutcomeRetracted, nil, bigWrites(16)...), false},
		{"target count over bound", manyTargets, false},
		{"several new beliefs allowed", dupNewBeliefs, true},
	}
	for _, tc := range tests {
		err := tc.r.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestEvidenceRequestNormalizeValidate(t *testing.T) {
	r := EvidenceRequest{Ref: bref("b", 1)}.Normalize()
	if r.MaxItems != 50 || r.MaxBytes != 16<<10 || r.MaxDepth != 8 {
		t.Fatalf("defaults: %+v", r)
	}
	r = EvidenceRequest{Ref: bref("b", 1), MaxItems: 7, MaxBytes: 9, MaxDepth: 2}.Normalize()
	if r.MaxItems != 7 || r.MaxBytes != 9 || r.MaxDepth != 2 {
		t.Fatalf("set values must be kept: %+v", r)
	}
	tests := []struct {
		name string
		r    EvidenceRequest
		ok   bool
	}{
		{"defaults", EvidenceRequest{Ref: bref("b", 1)}, true},
		{"maxima", EvidenceRequest{Ref: bref("b", 1), MaxItems: 200, MaxBytes: 64 << 10, MaxDepth: 32}, true},
		{"items over", EvidenceRequest{Ref: bref("b", 1), MaxItems: 201}, false},
		{"bytes over", EvidenceRequest{Ref: bref("b", 1), MaxBytes: 64<<10 + 1}, false},
		{"depth over", EvidenceRequest{Ref: bref("b", 1), MaxDepth: 33}, false},
		{"negative items", EvidenceRequest{Ref: bref("b", 1), MaxItems: -1}, false},
		{"bad ref", EvidenceRequest{Ref: bref("", 1)}, false},
		{"correction ref", EvidenceRequest{Ref: MemoryRef{Kind: RefCorrection, ID: "c", Revision: 1}}, true},
	}
	for _, tc := range tests {
		if err := tc.r.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestEvidenceResultValidate(t *testing.T) {
	tests := []struct {
		name string
		r    EvidenceResult
		ok   bool
	}{
		{"complete", EvidenceResult{}, true},
		{"truncated with cursor", EvidenceResult{Truncated: true, TruncationReason: "items", Cursor: "c"}, true},
		{"truncated without cursor and reason", EvidenceResult{Truncated: true, TruncationReason: "depth"}, false},
		{"truncated without cursor with no_continuation", EvidenceResult{Truncated: true, TruncationReason: "depth", NoContinuation: "depth limit"}, true},
		{"truncated unknown reason", EvidenceResult{Truncated: true, TruncationReason: "x", Cursor: "c"}, false},
		{"cursor without truncation", EvidenceResult{Cursor: "c"}, false},
		{"oversized quote with no_continuation", EvidenceResult{Truncated: true, TruncationReason: TruncatedOversizedQuote, NoContinuation: "quote over max_bytes"}, true},
		{"oversized quote without no_continuation", EvidenceResult{Truncated: true, TruncationReason: TruncatedOversizedQuote}, false},
		{"oversized quote with cursor", EvidenceResult{Truncated: true, TruncationReason: TruncatedOversizedQuote, Cursor: "c", NoContinuation: "x"}, false},
		{"oversized quote reason without truncation", EvidenceResult{TruncationReason: TruncatedOversizedQuote}, false},
	}
	for _, tc := range tests {
		if err := tc.r.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestEvidenceOverlaps(t *testing.T) {
	other := EvidenceRef{Span: &SpanRef{EventID: "e2", Revision: 1, PartIndex: 0, Start: 0, End: 10}}
	laterRev := EvidenceRef{Span: &SpanRef{EventID: "e1", Revision: 9, PartIndex: 0, Start: 0, End: 10}}
	tests := []struct {
		name string
		a, b EvidenceRef
		want bool
	}{
		{"span overlap", evSpan("e1", 0, 0, 10), evSpan("e1", 0, 5, 15), true},
		{"span contained", evSpan("e1", 0, 0, 10), evSpan("e1", 0, 2, 4), true},
		{"span identical", evSpan("e1", 0, 3, 7), evSpan("e1", 0, 3, 7), true},
		{"adjacent half-open", evSpan("e1", 0, 0, 10), evSpan("e1", 0, 10, 20), false},
		{"adjacent reversed", evSpan("e1", 0, 10, 20), evSpan("e1", 0, 0, 10), false},
		{"one byte overlap", evSpan("e1", 0, 0, 10), evSpan("e1", 0, 9, 20), true},
		{"disjoint", evSpan("e1", 0, 0, 5), evSpan("e1", 0, 8, 20), false},
		{"different part", evSpan("e1", 0, 0, 10), evSpan("e1", 1, 0, 10), false},
		{"event vs span same event", evEvent("e1"), evSpan("e1", 3, 0, 1), true},
		{"span vs event same event", evSpan("e1", 3, 0, 1), evEvent("e1"), true},
		{"event vs span different event", evEvent("e1"), evSpan("e2", 0, 0, 1), false},
		{"span different events", evSpan("e1", 0, 0, 10), other, false},
		{"event vs event same", evEvent("e1"), evEvent("e1"), true},
		{"event vs event different", evEvent("e1"), evEvent("e2"), false},
		{"event-level different revision", EvidenceRef{Event: &SourceRef{EventID: "e1", Revision: 5}}, evEvent("e1"), true},
		{"different span revisions of one event overlap", evSpan("e1", 0, 0, 10), laterRev, true},
		{"different revisions, disjoint ranges still overlap", evSpanRev("e1", 1, 0, 0, 5), evSpanRev("e1", 2, 0, 50, 60), true},
		{"different revisions, different parts still overlap", evSpanRev("e1", 1, 0, 0, 5), evSpanRev("e1", 2, 3, 0, 5), true},
		{"same revision, same part, disjoint", evSpanRev("e1", 4, 0, 0, 5), evSpanRev("e1", 4, 0, 6, 9), false},
		{"same revision, same part, intersecting", evSpanRev("e1", 4, 2, 0, 5), evSpanRev("e1", 4, 2, 4, 9), true},
		{"same revision, different parts, same bytes", evSpanRev("e1", 4, 0, 0, 5), evSpanRev("e1", 4, 1, 0, 5), false},
		{"event revision vs span of other revision", EvidenceRef{Event: &SourceRef{EventID: "e1", Revision: 7}}, evSpanRev("e1", 2, 0, 0, 1), true},
		{"event-level with revision zero", EvidenceRef{Event: &SourceRef{EventID: "e1"}}, evSpanRev("e1", 2, 0, 0, 1), true},
		{"malformed overlaps nothing", EvidenceRef{}, evEvent("e1"), false},
		{"empty event id overlaps nothing", EvidenceRef{Event: &SourceRef{}}, EvidenceRef{Event: &SourceRef{}}, false},
	}
	for _, tc := range tests {
		if got := EvidenceOverlaps(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
		if got := EvidenceOverlaps(tc.b, tc.a); got != tc.want {
			t.Errorf("%s (swapped): got %v want %v", tc.name, got, tc.want)
		}
	}
}
