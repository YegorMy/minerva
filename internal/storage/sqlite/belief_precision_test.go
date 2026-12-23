package sqlite

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

// legacyWrite is a fixed pre-precision write: its belief_v1 digest and stored revision body
// must stay byte-identical when the time-precision fields are absent.
func legacyWrite() model.BeliefWrite {
	vf := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	oc := time.Date(2026, 3, 5, 10, 11, 12, 0, time.UTC)
	return model.BeliefWrite{SpaceID: "a", RequestID: "legacy-1", Statement: "stmt", StatementLang: "en", RecordKind: model.RecordFact,
		Attribution: model.AttributionUser, Basis: model.BasisReported, Status: model.StatusActive,
		Scope: model.Scope{Global: true}, HomeContexts: []string{"ctx"},
		Evidence:  []model.EvidenceRef{{Span: &model.SpanRef{EventID: "a/e1", Revision: 1, PartIndex: 0, Start: 0, End: 4}}},
		ValidFrom: &vf, OccurredAt: &oc, Reason: "r"}
}

func TestLegacyBeliefV1DigestAndBodyGolden(t *testing.T) {
	w := legacyWrite()
	d, err := schemeDigest(model.DigestBeliefV1, canonicalWrite(w))
	if err != nil {
		t.Fatal(err)
	}
	const wantDigest = "e3304c6c308f78e355eb7ecb1c6443ce6baa814dbdadf199a5145a743d1b5da1"
	if d != wantDigest {
		t.Fatalf("belief_v1 digest of a precision-free write moved: %s", d)
	}
}

func TestLegacyBeliefBodyGolden(t *testing.T) {
	w := legacyWrite()
	rec := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	b := model.Belief{ID: "b1", SpaceID: "a", Revision: 1, Statement: w.Statement, StatementLang: w.StatementLang, RecordKind: w.RecordKind,
		Attribution: w.Attribution, Basis: w.Basis, Status: w.Status, Scope: w.Scope, HomeContexts: w.HomeContexts, Evidence: w.Evidence,
		ValidFrom: w.ValidFrom, OccurredAt: w.OccurredAt, RecordedAt: rec, Author: "p", Reason: w.Reason}
	body, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"id":"b1","space_id":"a","revision":1,"statement":"stmt","statement_lang":"en","record_kind":"fact","attribution":"user","basis":"reported","status":"active","scope":{"global":true},"home_context_ids":["ctx"],"evidence":[{"span":{"event_id":"a/e1","revision":1,"part_index":0,"utf8_start":0,"utf8_end":4}}],"valid_from":"2026-03-04T00:00:00Z","occurred_at":"2026-03-05T10:11:12Z","recorded_at":"2026-04-01T00:00:00Z","author":"p","reason":"r"}`
	if string(body) != want {
		t.Fatalf("legacy revision body moved: %s", body)
	}
}

func TestLegacyWriteReplaysAndPrecisionChangesDigest(t *testing.T) {
	f := bfx(t)
	w := bw("", 0, "legacy-1", model.StatusActive, span("a/e1", 0, 10))
	vf := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	w.ValidFrom = &vf
	r1 := mustRemember(t, f, w)
	r2 := mustRemember(t, f, w)
	if !r2.Replayed || r2.Ref != r1.Ref {
		t.Fatalf("a precision-free write must replay: %+v", r2)
	}
	// the same request id with a precision added is a different payload: conflict, no silent swap
	p := w
	p.ValidFromPrecision = model.PrecisionDay
	_, err := f.s.Remember(f.ctx, owner, p)
	if !errors.Is(err, model.ErrConflict) {
		t.Fatalf("precision added under an old request id: %v", err)
	}
	dOld, _ := schemeDigest(model.DigestBeliefV1, canonicalWrite(w))
	dNew, _ := schemeDigest(model.DigestBeliefV1, canonicalWrite(p))
	if dOld == dNew {
		t.Fatal("precision must change the digest")
	}
}

func TestPrecisionSurvivesRevisionBodyReadAndExport(t *testing.T) {
	f := bfx(t)
	day := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	inst := time.Date(2026, 3, 5, 10, 11, 12, 0, time.UTC)
	w := bw("", 0, "prec-1", model.StatusActive, span("a/e1", 0, 10))
	w.ValidFrom, w.ValidFromPrecision = &day, model.PrecisionDay
	w.OccurredAt, w.OccurredAtPrecision = &inst, model.PrecisionInstant
	r := mustRemember(t, f, w)

	var body string
	if err := f.s.db.QueryRow("SELECT body FROM belief_revisions WHERE belief_id=? AND revision=1", r.Ref.ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"valid_from_precision":"day"`, `"occurred_at_precision":"instant"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("revision body lacks %s: %s", want, body)
		}
	}
	if strings.Contains(body, "valid_until_precision") {
		t.Fatalf("empty precision must be omitted: %s", body)
	}
	var b model.Belief
	if err := json.Unmarshal([]byte(body), &b); err != nil || b.ValidFromPrecision != model.PrecisionDay || b.OccurredAtPrecision != model.PrecisionInstant || b.ValidUntilPrecision != "" {
		t.Fatalf("decoded belief %+v %v", b, err)
	}

	// read path
	v, err := f.s.OpenMemory(f.ctx, owner, r.Ref)
	if err != nil || v.Belief == nil || v.Belief.ValidFromPrecision != model.PrecisionDay || v.Belief.OccurredAtPrecision != model.PrecisionInstant {
		t.Fatalf("OpenMemory %+v %v", v, err)
	}

	// export path
	dst := filepath.Join(t.TempDir(), "export.jsonl")
	if err := f.s.Export(f.ctx, owner, "a", dst); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	found := false
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var rec struct {
			Type   string        `json:"type"`
			Belief *model.Belief `json:"belief"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Type == "belief_revision" && rec.Belief != nil && rec.Belief.ID == r.Ref.ID {
			found = true
			if rec.Belief.ValidFromPrecision != model.PrecisionDay || rec.Belief.OccurredAtPrecision != model.PrecisionInstant || !strings.Contains(sc.Text(), `"valid_from_precision":"day"`) {
				t.Fatalf("export lost precision: %s", sc.Text())
			}
		}
	}
	if !found {
		t.Fatal("belief revision not exported")
	}
}

func TestPrecisionValidationRejectsWithoutTime(t *testing.T) {
	f := bfx(t)
	w := bw("", 0, "prec-bad", model.StatusActive, span("a/e1", 0, 10))
	w.ValidFromPrecision = model.PrecisionDay // no ValidFrom
	if _, err := f.s.Remember(f.ctx, owner, w); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("precision without time accepted: %v", err)
	}
}
