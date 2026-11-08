package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/runner"
)

// Regression tests for the Sol review of 423aec1 (RFC-012-e1-artifact-423aec1-review-sol).

func TestReviewWireMustMatchCanonical(t *testing.T) {
	b := testBuild()
	b.Contexts[0].Segments[0].WireInput = []byte(`{"conversation_id":"c1","context_id":"ctx1","events":[{"event_id":"e1#r1/0","role":"user","speaker":null,"time":null,"text":"NOT THE CANONICAL TEXT"}]}`)
	if _, err := WriteExport(filepath.Join(t.TempDir(), "ex"), b); err == nil {
		t.Fatal("WriteExport accepted wire/canonical disagreement")
	}
	// missing wire event for an alias, extra wire event, wrong context, repeated event
	good := testBuild()
	seg := good.Contexts[0].Segments[0]
	var w WireConversation
	if err := DecodeStrict(seg.WireInput, &w); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*WireConversation){
		"missing event": func(w *WireConversation) { w.Events = w.Events[:1] },
		"extra event": func(w *WireConversation) {
			w.Events = append(w.Events, WireEvent{EventID: "zz", Role: "user", Text: "x"})
		},
		"other context": func(w *WireConversation) { w.ContextID = "other" },
		"repeat":        func(w *WireConversation) { w.Events[1] = w.Events[0] },
		"text changed":  func(w *WireConversation) { w.Events[0].Text += "!" },
	} {
		c := w
		c.Events = append([]WireEvent(nil), w.Events...)
		mut(&c)
		bb := testBuild()
		bb.Contexts[0].Segments[0].WireInput, _ = MarshalWire(c)
		if _, err := WriteExport(filepath.Join(t.TempDir(), "ex"), bb); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestReviewWireMismatchDetectedOnRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ex")
	m, err := WriteExport(dir, testBuild())
	if err != nil {
		t.Fatal(err)
	}
	seg := m.Contexts[0].Segments[0]
	// replace the wire by another consistent-looking one and fix the manifest hash by rewriting it
	wire := []byte(strings.Replace(mustRead(t, filepath.Join(dir, seg.WireInputPath)), "hello world", "HELLO WORLD", 1))
	os.WriteFile(filepath.Join(dir, seg.WireInputPath), wire, 0o600)
	m.Contexts[0].Segments[0].WireInputSHA256 = SHA256Hex(wire)
	raw, _ := Marshal(m)
	os.WriteFile(filepath.Join(dir, ManifestName), raw, 0o600)
	if _, err := ReadExport(dir); err == nil {
		t.Fatal("wire text differing from the canonical slice accepted on read")
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReviewAliasesAreHashBound(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ex")
	m, err := WriteExport(dir, testBuild())
	if err != nil {
		t.Fatal(err)
	}
	ex, err := ReadExport(dir)
	if err != nil {
		t.Fatal(err)
	}
	seg := m.Contexts[0].Segments[0]
	als, _ := ex.Aliases(seg)
	als[0].Alias = "alias-never-issued"
	var lines []byte
	for _, a := range als {
		ln, _ := JSONLine(a)
		lines = append(lines, ln...)
	}
	os.WriteFile(filepath.Join(dir, seg.AliasesPath), lines, 0o600)
	if _, err := ReadExport(dir); err == nil {
		t.Fatal("mutated alias mapping accepted under an unchanged manifest")
	}
}

func TestReviewUTF8SliceBoundaries(t *testing.T) {
	cb := []byte("ёж") // 4 bytes, rune boundaries at 0, 2, 4
	h := SHA256Hex(cb)
	for _, c := range []struct {
		s, e int
		ok   bool
	}{{0, 2, true}, {2, 4, true}, {0, 4, true}, {1, 2, false}, {0, 3, false}, {1, 3, false}} {
		b := testBuild()
		seg := &b.Contexts[0].Segments[0]
		seg.Canonical = map[string][]byte{h: cb}
		seg.Aliases = []Alias{{Alias: "e", EventID: "e", Revision: 1, PartIndex: 0, SliceStart: c.s, SliceEnd: c.e, CanonicalTextSHA256: h}}
		wire, _ := MarshalWire(WireConversation{ConversationID: "c1", ContextID: "ctx1", Events: []WireEvent{{EventID: "e", Role: "user", Text: string(cb[c.s:c.e])}}})
		seg.WireInput = wire
		_, err := WriteExport(filepath.Join(t.TempDir(), "ex"), b)
		if (err == nil) != c.ok {
			t.Errorf("slice %d:%d ok=%v err=%v", c.s, c.e, c.ok, err)
		}
	}
}

func TestReviewCanonicalMustBeUTF8(t *testing.T) {
	cb := []byte{0xff, 0xfe}
	h := SHA256Hex(cb)
	b := testBuild()
	seg := &b.Contexts[0].Segments[0]
	seg.Canonical = map[string][]byte{h: cb}
	seg.Aliases = []Alias{{Alias: "e", EventID: "e", Revision: 1, SliceEnd: 2, CanonicalTextSHA256: h}}
	if _, err := WriteExport(filepath.Join(t.TempDir(), "ex"), b); err == nil {
		t.Fatal("non-UTF-8 canonical accepted")
	}
}

func okBundle(t *testing.T) (dir string, s AttemptStarted, f AttemptFinished) {
	dir = t.TempDir()
	task := sha("a")
	f = writeBundle(t, dir, task, "a1", 2)
	f.Schema, f.Type = JournalSchema, TypeAttemptFinished
	return dir, started(task, "a1"), f
}

func TestReviewBundleNeedsCompleteProvenance(t *testing.T) {
	dir, s, f := okBundle(t)
	if _, err := LoadAttemptBundle(dir, withSchema(s), f); err != nil {
		t.Fatal(err)
	}
	// empty provenance for admitted records
	os.WriteFile(filepath.Join(dir, f.Result.ProvenanceRef), nil, 0o600)
	g := f
	r := *f.Result
	r.ProvenanceSHA256 = SHA256Hex(nil)
	g.Result = &r
	if _, err := LoadAttemptBundle(dir, withSchema(s), g); err == nil {
		t.Fatal("missing provenance accepted")
	}
}

func withSchema(s AttemptStarted) AttemptStarted {
	s.Schema, s.Type = JournalSchema, TypeAttemptStarted
	return s
}

func TestReviewBundleBoundToTask(t *testing.T) {
	dir, s, f := okBundle(t)
	s.TaskID = sha("b") // the journal says this attempt belongs to a different task
	if _, err := LoadAttemptBundle(dir, withSchema(s), f); err == nil {
		t.Fatal("records for another task accepted")
	}
	dir, s, f = okBundle(t)
	s.Arm = "B"
	if _, err := LoadAttemptBundle(dir, withSchema(s), f); err == nil {
		t.Fatal("arm mismatch accepted")
	}
	dir, s, f = okBundle(t)
	s.AttemptID = "other"
	if _, err := LoadAttemptBundle(dir, withSchema(s), f); err == nil {
		t.Fatal("attempt mismatch accepted")
	}
	// extra provenance row for a citation that does not exist
	dir, s, f = okBundle(t)
	recs, _ := ReadRecords([]byte(mustRead(t, filepath.Join(dir, f.Result.RecordsRef))))
	extra := Provenance{UnitID: recs[0].UnitID, AttemptID: "a1", CitationIndex: 5, OriginalSourceIndices: []int{0}, Alias: "a",
		QuoteSHA256: SHA256Hex([]byte("q")), Quote: "q"}
	pb := []byte(mustRead(t, filepath.Join(dir, f.Result.ProvenanceRef)))
	l, _ := JSONLine(extra)
	pb = append(pb, l...)
	os.WriteFile(filepath.Join(dir, f.Result.ProvenanceRef), pb, 0o600)
	r := *f.Result
	r.ProvenanceSHA256 = SHA256Hex(pb)
	f.Result = &r
	if _, err := LoadAttemptBundle(dir, withSchema(s), f); err == nil {
		t.Fatal("provenance for a nonexistent citation accepted")
	}
	// unsafe ref rejected at the public boundary
	dir, s, f = okBundle(t)
	r = *f.Result
	r.OutputRef = "attempts/a1/../../x"
	f.Result = &r
	if _, err := LoadAttemptBundle(dir, withSchema(s), f); err == nil {
		t.Fatal("unsafe ref accepted")
	}
}

func TestReviewSpanDedupIgnoresDiagnosticHash(t *testing.T) {
	r := goodRecord()
	c := r.Citations[0]
	c.PartSHA256 = sha("a")
	r.Citations = append(r.Citations, c)
	if r.Validate() == nil {
		t.Fatal("same canonical span counted twice because the diagnostic hash differs")
	}
	r = goodRecord()
	r.Citations[0].PartSHA256 = "zz"
	if r.Validate() == nil {
		t.Fatal("malformed part_sha256 accepted")
	}
}

func TestReviewInferenceFlagConsistent(t *testing.T) {
	r := goodRecord() // inferred, one event, flagged
	r.Flags = []string{}
	if r.Validate() == nil {
		t.Fatal("missing violation flag accepted")
	}
	r = goodRecord()
	r.Citations = append(r.Citations, r.Citations[0])
	r.Citations[1].EventID = "e2"
	if r.Validate() == nil { // two distinct events but flagged
		t.Fatal("spurious flag accepted")
	}
	r.Flags = []string{}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestReviewUsageSemantics(t *testing.T) {
	pt, h := loadTable(t)
	base := runner.Usage{AdapterAttempts: 1, InputTokens: i64(100), CacheReadTokens: i64(0), OutputTokens: i64(10)}
	if c := DeriveCost(pt, h, "anthropic/claude-haiku-5-5", base); c.DerivedUSD != nil || c.UnknownReason == nil {
		t.Fatalf("unknown cache write priced: %+v", c)
	}
	u := base
	u.CacheReadTokens, u.CacheWriteTokens = i64(30), i64(20)
	u.InputTokens = i64(100)                                                          // total: 50 uncached
	if c := DeriveCost(pt, h, "anthropic/claude-haiku-5-5", u); c.DerivedUSD != nil { // 5m and 1h rates differ
		t.Fatal("ambiguous cache-write rate priced")
	}
	mp := pt.Models["anthropic/claude-haiku-5-5"]
	mp.CacheWrite1h = nil
	pt.Models["anthropic/claude-haiku-5-5"] = mp
	c := DeriveCost(pt, h, "anthropic/claude-haiku-5-5", u)
	// haiku: 50*.10 + 30*.01 + 20*.125 + 10*.50 = 5 + .3 + 2.5 + 5 = 12.8 -> 0.0000128
	if c.DerivedUSD == nil || *c.DerivedUSD != "0.0000128" || c.BillableBuckets.InputTokens != 50 {
		t.Fatalf("%+v", c)
	}
	u.CacheWriteTokens = i64(80) // 30+80 > 100
	if c := DeriveCost(pt, h, "anthropic/claude-haiku-5-5", u); c.DerivedUSD != nil {
		t.Fatal("negative uncached priced")
	}
	// openai: cached is a subset of the total, never added on top
	o := runner.Usage{AdapterAttempts: 1, InputTokens: i64(1000), CacheReadTokens: i64(400), CacheWriteTokens: i64(0), OutputTokens: i64(200)}
	if c := DeriveCost(pt, h, "openai/gpt-6-luna", o); c.DerivedUSD == nil || *c.DerivedUSD != "0.000164" {
		t.Fatalf("%+v", c)
	}
	// openai cache writes are priced at the cache_write rate: 599*.1 + 400*.01 + 1*.125 + 200*.5 = 164.025
	o.CacheWriteTokens = i64(1)
	if c := DeriveCost(pt, h, "openai/gpt-6-luna", o); c.DerivedUSD == nil || *c.DerivedUSD != "0.000164025" || c.BillableBuckets.CacheWriteTokens != 1 {
		t.Fatalf("%+v", c)
	}
	// long-context tier uses long_context.cache_write (0.25): 300000 total, 100 written
	o.InputTokens, o.CacheReadTokens, o.CacheWriteTokens = i64(300000), i64(0), i64(100)
	if c := DeriveCost(pt, h, "openai/gpt-6-luna", o); c.DerivedUSD == nil || *c.DerivedUSD != "0.060155" { // 299900*.2 + 100*.25 + 200*.75 = 60155
		t.Fatalf("%+v", c)
	}
	// a missing write rate makes a positive write unknown
	mp = pt.Models["openai/gpt-6-luna"]
	mp.CacheWrite = nil
	pt.Models["openai/gpt-6-luna"] = mp
	o.InputTokens, o.CacheReadTokens, o.CacheWriteTokens = i64(1000), i64(0), i64(1)
	if c := DeriveCost(pt, h, "openai/gpt-6-luna", o); c.DerivedUSD != nil {
		t.Fatal("cache write without a rate priced")
	}
}

func TestReviewBoundBreach(t *testing.T) {
	l := OpenLedger(filepath.Join(t.TempDir(), "ledger.jsonl"))
	ceil := MustMoney("1")
	if err := l.Reserve(res("a", "w2", "0.1"), ceil); err != nil {
		t.Fatal(err)
	}
	ra, _ := ReservationID("run", "a")
	if err := l.Settle(ra, MustMoney("0.2")); !errors.Is(err, ErrBoundBreach) {
		t.Fatalf("breach not reported: %v", err)
	}
	tot, _ := l.Totals()
	if tot.Settled.String() != "0.2" || tot.BreachCount != 1 || tot.BreachExcess.String() != "0.1" {
		t.Fatalf("truth not recorded: %+v", tot)
	}
	if err := l.Reserve(res("b", "w2", "0.1"), ceil); !errors.Is(err, ErrBoundBreach) {
		t.Fatalf("admission continued after a breach: %v", err)
	}
}

func TestReviewJournalLockBeforeRead(t *testing.T) {
	dir := t.TempDir()
	task := sha("a")
	j, _ := OpenJournal(dir)
	j.AppendStarted(started(task, "a1"))
	// a second opener cannot read, repair or truncate while the first holds the lock
	if _, err := OpenJournal(dir); err == nil {
		t.Fatal("second writer got in")
	}
	j.Close()
	p := filepath.Join(dir, JournalName)
	before, _ := os.ReadFile(p)
	os.WriteFile(p, append(before, "{torn"...), 0o600)
	j1, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if j1.Repaired == nil || j1.Repaired.Offset != int64(len(before)) {
		t.Fatalf("%+v", j1.Repaired)
	}
	j1.Close()
	after, _ := os.ReadFile(p)
	if string(after) != string(before) {
		t.Fatal("acknowledged rows were lost")
	}
}

func TestReviewPrivateModesAndBoundedReads(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ex")
	if _, err := WriteExport(dir, testBuild()); err != nil {
		t.Fatal(err)
	}
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if m := info.Mode().Perm(); (info.IsDir() && m != 0o700) || (!info.IsDir() && m != 0o600) {
			t.Errorf("%s has mode %o", p, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	jd := t.TempDir()
	j, _ := OpenJournal(jd)
	j.Close()
	if st, _ := os.Stat(filepath.Join(jd, JournalName)); st.Mode().Perm() != 0o600 {
		t.Errorf("journal mode %o", st.Mode().Perm())
	}
	lp := filepath.Join(t.TempDir(), "l.jsonl")
	OpenLedger(lp).Totals()
	if st, _ := os.Stat(lp); st.Mode().Perm() != 0o600 {
		t.Errorf("ledger mode %o", st.Mode().Perm())
	}
	// size limit enforced on the opened file
	big := filepath.Join(t.TempDir(), "big")
	os.WriteFile(big, make([]byte, 100), 0o600)
	if _, err := ReadFileLimited(big, 99); err == nil {
		t.Fatal("oversize file read")
	}
	if b, err := ReadFileLimited(big, 100); err != nil || len(b) != 100 {
		t.Fatal(err)
	}
}

func TestReviewSymlinksRefusedInsideArtifacts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ex")
	m, err := WriteExport(dir, testBuild())
	if err != nil {
		t.Fatal(err)
	}
	seg := m.Contexts[0].Segments[0]
	// replace the wire file by a symlink to a file with identical bytes
	real := filepath.Join(t.TempDir(), "w.json")
	os.WriteFile(real, []byte(mustRead(t, filepath.Join(dir, seg.WireInputPath))), 0o600)
	os.Remove(filepath.Join(dir, seg.WireInputPath))
	if err := os.Symlink(real, filepath.Join(dir, seg.WireInputPath)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadExport(dir); err == nil {
		t.Fatal("symlinked wire input followed")
	}
	// a symlinked directory component too
	dir2 := filepath.Join(t.TempDir(), "ex2")
	WriteExport(dir2, testBuild())
	moved := filepath.Join(t.TempDir(), "canonical")
	os.Rename(filepath.Join(dir2, "canonical"), moved)
	os.Symlink(moved, filepath.Join(dir2, "canonical"))
	if _, err := ReadExport(dir2); err == nil {
		t.Fatal("symlinked directory followed")
	}
}
