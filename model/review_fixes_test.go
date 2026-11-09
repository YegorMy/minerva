package model

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func acks(n int) []MemoryRef {
	out := make([]MemoryRef, n)
	for i := range out {
		out[i] = MemoryRef{Kind: RefCorrection, ID: fmt.Sprintf("c%d", i), Revision: 1}
	}
	return out
}

func TestAcknowledgesBound(t *testing.T) {
	for _, tc := range []struct {
		n  int
		ok bool
	}{{MaxAcknowledges, true}, {MaxAcknowledges + 1, false}, {65537, false}} {
		w := goodWrite()
		w.RequestID = "r"
		w.Acknowledges = acks(tc.n)
		for name, err := range map[string]error{"Validate": w.Validate(), "ValidateForRemember": w.ValidateForRemember()} {
			if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
				t.Errorf("%s with %d acknowledges: err=%v", name, tc.n, err)
			}
		}
	}
	tgt := bref("b1", 2)
	for _, tc := range []struct {
		n  int
		ok bool
	}{{MaxAcknowledges, true}, {MaxAcknowledges + 1, false}} {
		hw := headWrite(tgt, StatusRetracted, Scope{})
		hw.Acknowledges = acks(tc.n)
		c := goodCorrection()
		c.Outcome = OutcomeRetracted
		r := ReviseRequest{SpaceID: "personal", RequestID: "r1", Correction: c, Writes: []BeliefWrite{hw}}
		if err := r.Validate(); (err == nil) != tc.ok {
			t.Errorf("revise with %d nested acknowledges: err=%v", tc.n, err)
		}
	}
}

func TestRecallAdmissionSpaceAndBlankQuery(t *testing.T) {
	for name, r := range map[string]RecallRequest{
		"missing_space": {Queries: []string{"tea"}},
		"blank_query":   {SpaceID: "s", Queries: []string{" \t\n "}},
		"one_blank":     {SpaceID: "s", Queries: []string{"tea", "  "}},
	} {
		if err := r.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if err := (RecallRequest{SpaceID: "s", Queries: []string{"tea"}}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMalformedEvidenceOverlapsNothing(t *testing.T) {
	valid := EvidenceRef{Event: &SourceRef{EventID: "e", Revision: 1}}
	for _, bad := range []EvidenceRef{
		{Event: &SourceRef{EventID: "e", Revision: -1}},
		{Span: &SpanRef{EventID: "e", Revision: 1, Start: 0, End: 0}},
		{Span: &SpanRef{EventID: "e", Revision: 1, PartIndex: -1, Start: 0, End: 1}},
		{Span: &SpanRef{EventID: "e", Revision: 0, Start: 0, End: 1}},
	} {
		if bad.Validate() == nil {
			t.Fatalf("probe is not malformed: %+v", bad)
		}
		if EvidenceOverlaps(bad, valid) || EvidenceOverlaps(valid, bad) || EvidenceOverlaps(bad, bad) {
			t.Errorf("malformed ref overlaps: %+v", bad)
		}
	}
	if !EvidenceOverlaps(valid, valid) {
		t.Error("valid event refs of one event must overlap")
	}
}

func TestBeliefBatchItemRefBodyIdentity(t *testing.T) {
	ref := bref("A", 2)
	for _, b := range []Belief{{ID: "B", Revision: 2}, {ID: "A", Revision: 3}} {
		b := b
		if err := (BeliefBatchItem{Ref: ref, Belief: &b}).Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted ref %+v with body %s@%d: %v", ref, b.ID, b.Revision, err)
		}
	}
	if err := (BeliefBatchItem{Ref: ref, Belief: &Belief{ID: "A", Revision: 2}}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (BeliefBatchItem{Ref: ref, Oversized: true}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidLangShape(t *testing.T) {
	for _, s := range []string{"", "en", "ru", "eng", "en-US", "zh-Hant-TW", "sl-rozaj-biske", "abcde", "abcdefgh",
		"en-US-u-ca-gregory-nu-latn-co-phonebk-x-note", "de-419"} {
		if !validLang(s) {
			t.Errorf("rejected %q", s)
		}
	}
	for _, s := range []string{"ru--RU", "123", "r", "abcd", "abcdefghi", "-en", "en-", "en_US", "en-U$", "e1", "en-abcdefghi",
		"en-" + strings.Repeat("abcdefg-", 8) + "x", "ру"} {
		if validLang(s) {
			t.Errorf("accepted %q", s)
		}
	}
}
