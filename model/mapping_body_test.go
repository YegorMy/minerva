package model

// RFC-014 P2.2b-b2 mapping body (Opus spec addition).
//
// vector                                                        -> test
//
//	canonical encode is stable, nil slices are [] not null        TestMappingBodyEncodeIsCanonical
//	encode -> decode -> encode is byte-stable                     TestMappingBodyRoundTripIsByteStable
//	wrong version / unknown field / trailing data / junk refused  TestMappingBodyDecodeIsStrict
//	accepted-with-note / rejected-with-cause round trip           TestMappingBodyNotesAndCausesSurvive
//	all_rejected stays all_rejected; outcome is never inferred    TestMappingBodyAllRejectedIsNotEmpty
//	decode rejects members/dispositions mismatch, bad outcome     TestMappingBodyDecodeChecksConsistency
//	metadata is derivable from the body; a record that differs
//	    is refused                                                TestMappingBodyMetaAndRecordCheck
//	(RecordMapping replay with a re-encoded body: morpheus TestB2_E10_ReencodedBodyIsReplay)

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func sampleBody() MappingBody {
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	key := MemberKey{WorkKey: strings.Repeat("a", 64), Epoch: 1, Kind: MemberWrite, Local: "i1"}
	return MappingBody{
		Version: MappingBodyVersion,
		Outcome: MappingMapped,
		Members: []MappingMember{{
			Member: PlanMember{Key: key, Write: BeliefWrite{SpaceID: "a", Statement: "stmt <&> i1", RecordKind: "fact", Basis: BasisReported, Status: StatusActive, OccurredAt: &at}, Status: PlanStatusActive},
			Spans:  []SpanRef{{EventID: "e1", Revision: 1, PartIndex: 0, Start: 0, End: 5}},
		}},
		Dispositions: []MappingDisposition{
			{LocalID: "i1", Notes: []ReasonCode{ReasonTimeAnchorUnknown}},
			{LocalID: "i2", Rejected: true, Reason: ReasonEvidenceUnresolved, Cause: ReasonQuoteAmbiguous},
		},
	}
}

func TestMappingBodyEncodeIsCanonical(t *testing.T) {
	a, err := EncodeMappingBody(sampleBody())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := EncodeMappingBody(sampleBody())
	if !bytes.Equal(a, b) || bytes.HasSuffix(a, []byte("\n")) || bytes.Contains(a, []byte(`\u003c`)) || !bytes.Contains(a, []byte("<&>")) {
		t.Fatalf("not canonical: %s", a)
	}
	empty, err := EncodeMappingBody(MappingBody{Version: MappingBodyVersion, Outcome: MappingEmpty})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(empty, []byte(`"members":[]`)) || !bytes.Contains(empty, []byte(`"dispositions":[]`)) || bytes.Contains(empty, []byte("null")) {
		t.Fatalf("nil slices must encode as []: %s", empty)
	}
	if _, err := EncodeMappingBody(MappingBody{Version: "mapping_body/0"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a wrong version must not encode: %v", err)
	}
}

func TestMappingBodyRoundTripIsByteStable(t *testing.T) {
	for name, b := range map[string]MappingBody{"sample": sampleBody(), "empty": {Version: MappingBodyVersion, Outcome: MappingEmpty}} {
		first, err := EncodeMappingBody(b)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := DecodeMappingBody(first)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		second, err := EncodeMappingBody(dec)
		if err != nil || !bytes.Equal(first, second) {
			t.Fatalf("%s: round trip moved the bytes:\n%s\n%s (%v)", name, first, second, err)
		}
	}
}

func TestMappingBodyDecodeIsStrict(t *testing.T) {
	good, _ := EncodeMappingBody(sampleBody())
	for name, raw := range map[string][]byte{
		"wrong version": bytes.Replace(good, []byte("mapping_body/1"), []byte("mapping_body/2"), 1),
		"unknown field": bytes.Replace(good, []byte(`{"version"`), []byte(`{"extra":1,"version"`), 1),
		"trailing data": append(append([]byte(nil), good...), []byte(` {}`)...),
		"not json":      []byte("nope"),
		"empty":         nil,
	} {
		if _, err := DecodeMappingBody(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v, want ErrInvalid", name, err)
		}
	}
}

func allRejected() MappingBody {
	return MappingBody{Version: MappingBodyVersion, Outcome: MappingAllRejected,
		Dispositions: []MappingDisposition{{LocalID: "i1", Rejected: true, Reason: ReasonQuoteNotFound}, {LocalID: "i2", Rejected: true, Reason: ReasonEvidenceUnresolved, Cause: ReasonQuoteNotFound}}}
}

func TestMappingBodyNotesAndCausesSurvive(t *testing.T) {
	raw, err := EncodeMappingBody(sampleBody())
	if err != nil {
		t.Fatal(err)
	}
	b, err := DecodeMappingBody(raw)
	if err != nil {
		t.Fatal(err)
	}
	if d := b.Dispositions[0]; d.Rejected || len(d.Notes) != 1 || d.Notes[0] != ReasonTimeAnchorUnknown {
		t.Fatalf("accepted item note lost: %+v", d)
	}
	if d := b.Dispositions[1]; !d.Rejected || d.Reason != ReasonEvidenceUnresolved || d.Cause != ReasonQuoteAmbiguous {
		t.Fatalf("rejected cause lost: %+v", d)
	}
	if b.Members[0].Member.Write.OccurredAt == nil || b.Members[0].Member.Key.Local != "i1" {
		t.Fatalf("member lost: %+v", b.Members[0])
	}
}

func TestMappingBodyAllRejectedIsNotEmpty(t *testing.T) {
	raw, err := EncodeMappingBody(allRejected())
	if err != nil {
		t.Fatal(err)
	}
	b, err := DecodeMappingBody(raw)
	if err != nil || b.Outcome != MappingAllRejected || len(b.Members) != 0 || len(b.Dispositions) != 2 {
		t.Fatalf("%+v %v", b, err)
	}
	e := allRejected()
	e.Outcome = MappingEmpty // zero members but two items: empty is a lie
	if _, err := EncodeMappingBody(e); !errors.Is(err, ErrInvalid) {
		t.Fatalf("all-rejected body labelled empty must not encode: %v", err)
	}
	m, err := b.Meta()
	if err != nil || m.Outcome != MappingAllRejected || m.ItemsTotal != 2 || m.ItemsRejected != 2 || m.ItemsAccepted != 0 {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestMappingBodyDecodeChecksConsistency(t *testing.T) {
	enc := func(mod func(b *MappingBody)) []byte {
		b := sampleBody()
		mod(&b)
		raw, err := encodeUnchecked(b)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for name, raw := range map[string][]byte{
		"member for a rejected item":       enc(func(b *MappingBody) { b.Members[0].Member.Key.Local = "i2" }),
		"accepted item without a member":   enc(func(b *MappingBody) { b.Members = nil }),
		"extra member":                     enc(func(b *MappingBody) { b.Members = append(b.Members, b.Members[0]) }),
		"outcome empty with items":         enc(func(b *MappingBody) { b.Outcome = MappingEmpty }),
		"outcome all_rejected with member": enc(func(b *MappingBody) { b.Outcome = MappingAllRejected }),
		"unknown outcome":                  enc(func(b *MappingBody) { b.Outcome = "applied" }),
		"duplicate local id":               enc(func(b *MappingBody) { b.Dispositions[1].LocalID = "i1" }),
		"wrong version":                    enc(func(b *MappingBody) { b.Version = "mapping_body/2" }),
	} {
		if _, err := DecodeMappingBody(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v, want ErrInvalid", name, err)
		}
	}
}

func TestMappingBodyMetaAndRecordCheck(t *testing.T) {
	b := sampleBody()
	raw, err := EncodeMappingBody(b)
	if err != nil {
		t.Fatal(err)
	}
	m, err := b.Meta()
	if err != nil {
		t.Fatal(err)
	}
	// counts include the note of the accepted item and the rejection; the cause is separate
	wantCounts := []ReasonCount{{ReasonEvidenceUnresolved, 1}, {ReasonTimeAnchorUnknown, 1}}
	if m.Outcome != MappingMapped || m.ItemsTotal != 2 || m.ItemsAccepted != 1 || m.ItemsRejected != 1 || len(m.Counts) != 2 || m.Counts[0] != wantCounts[0] || m.Counts[1] != wantCounts[1] ||
		len(m.EvidenceCauses) != 1 || m.EvidenceCauses[0] != (ReasonCount{ReasonQuoteAmbiguous, 1}) {
		t.Fatalf("meta %+v", m)
	}
	rec := MappingRecord{BodySHA256: sha256Hex(raw), Outcome: m.Outcome, ItemsTotal: m.ItemsTotal, ItemsAccepted: m.ItemsAccepted, ItemsRejected: m.ItemsRejected, Counts: m.Counts, EvidenceCauses: m.EvidenceCauses}
	if err := rec.CheckBody(raw); err != nil {
		t.Fatalf("consistent record refused: %v", err)
	}
	for name, mod := range map[string]func(r *MappingRecord){
		"outcome":   func(r *MappingRecord) { r.Outcome = MappingAllRejected },
		"accepted":  func(r *MappingRecord) { r.ItemsAccepted = 2; r.ItemsRejected = 0 },
		"counts":    func(r *MappingRecord) { r.Counts = r.Counts[:1] },
		"causes":    func(r *MappingRecord) { r.EvidenceCauses = nil },
		"body hash": func(r *MappingRecord) { r.BodySHA256 = sha256Hex([]byte("x")) },
	} {
		bad := rec
		mod(&bad)
		if err := bad.CheckBody(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v, want ErrInvalid", name, err)
		}
	}
	if err := rec.CheckBody([]byte("junk")); !errors.Is(err, ErrInvalid) {
		t.Errorf("junk body: %v", err)
	}
}

func sha256Hex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
