package artifact

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aluna/minerva/model"
	"aluna/minerva/runner"
)

func sha(c string) string { return strings.Repeat(c, 64) }

func TestMarshalNoEscapeNoLF(t *testing.T) {
	b, err := Marshal(map[string]string{"a": "<&>é"})
	if err != nil || string(b) != "{\"a\":\"<&>é\"}" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestIDGolden(t *testing.T) {
	task, err := TaskID(TaskIDParts{"run1", sha("f"), "snap1", sha("s"), "A", "seg1", "r0", sha("w"), sha("p"), sha("c"), sha("i")})
	if err != nil || task != "81615eb2f6a3573e762834394ea2120ada497224b3707dfe0e7cd7cfe3dc413e" {
		t.Fatalf("task %s %v", task, err)
	}
	u0, _ := UnitID(task, 0)
	u12, _ := UnitID(task, 12)
	if u0 != "5ad15c83585b8c791cf9682ba53a717dcd2fa6cd327fb5a42b89205231ff1082" ||
		u12 != "b60cd98289f08d1046a1ad1154402df6d906a653cd6e6a125725cc8578726e9b" {
		t.Fatalf("unit %s %s", u0, u12)
	}
	ss, err := SourceSnapshotSHA256([]SourceTuple{
		{"e2", 1, 0, sha("a")}, {"e1-1", 2, 0, sha("b")}, {"e1-1", 1, 0, sha("a")}, {"e1-1", 1, 0, sha("a")}})
	if err != nil || ss != "3c0df2f2ca58b344d88f4acb9d82026367d88b7b7c6b281767f4159df3dcb48e" {
		t.Fatalf("snapshot %s %v", ss, err)
	}
	if _, err := SourceSnapshotSHA256([]SourceTuple{{"e", 1, 0, sha("a")}, {"e", 1, 0, sha("b")}}); err == nil {
		t.Fatal("conflicting tuple accepted")
	}
	rid, _ := ReservationID("run1", "att1")
	if rid != "75738ea20c16f11b8269dde7eb1c4467da1cc6d18c0a0d588d93e05e0a4ef9e5" {
		t.Fatal(rid)
	}
}

func TestDecodeStrict(t *testing.T) {
	type T struct {
		A string  `json:"a"`
		B *string `json:"b"`
		C string  `json:"c,omitempty"`
	}
	ok := []string{`{"a":"x","b":null}`, `{"a":"x","b":"y","c":"z"}`}
	for _, s := range ok {
		var v T
		if err := DecodeStrict([]byte(s), &v); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	bad := []string{
		`{"a":"x","a":"y","b":null}`, // duplicate
		`{"a":"x","b":null,"z":1}`,   // unknown
		`{"A":"x","b":null}`,         // case variant
		`{"a":"x"}`,                  // missing field
		`{"a":"x","b":null} {}`,      // trailing
		`{"a":"x","b":null}x`,        // trailing garbage
		`[]`, ``, `{"a":"\ud800","b":null}`,
	}
	for _, s := range bad {
		var v T
		if err := DecodeStrict([]byte(s), &v); err == nil || !errors.Is(err, ErrFormat) {
			t.Errorf("%q accepted (%v)", s, err)
		}
	}
}

func testBuild() ExportBuild {
	c1, c2 := []byte("hello world, hello"), []byte("second text")
	h1, h2 := SHA256Hex(c1), SHA256Hex(c2)
	s, tm := "Anna", "2026-03-02T10:15:00Z"
	wire, _ := MarshalWire(WireConversation{ConversationID: "c1", ContextID: "ctx1", Events: []WireEvent{
		{EventID: "e1#r1/0", Role: "user", Speaker: &s, Time: &tm, Text: "hello world, hello"},
		{EventID: "e2#r1/0", Role: "assistant", Text: "second text"}}})
	return ExportBuild{Suite: SuiteSynth, SnapshotID: "snap1", InputFormat: InputFormat{ID: "e1-input/1", SHA256: sha("d")},
		Contexts: []ContextBuild{{ContextID: "ctx1", FamilyID: "fam1", Segments: []SegmentBuild{{
			SegmentID: "seg1", WireInput: wire,
			Aliases:   []Alias{{"e1#r1/0", "e1", 1, 0, 0, 18, h1}, {"e2#r1/0", "e2", 1, 0, 0, 11, h2}},
			Canonical: map[string][]byte{h1: c1, h2: c2}}}}}}
}

func TestExportRoundTripAndTamper(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ex")
	m, err := WriteExport(dir, testBuild())
	if err != nil {
		t.Fatal(err)
	}
	ex, err := ReadExport(dir)
	if err != nil || ex.Manifest.SourceSnapshotSHA256 != m.SourceSnapshotSHA256 {
		t.Fatal(err)
	}
	_, seg, ok := ex.Segment("seg1")
	if !ok {
		t.Fatal("segment")
	}
	w, _ := ex.WireInput(seg)
	if !strings.Contains(string(w), `"speaker":null`) || strings.HasSuffix(string(w), "\n") {
		t.Fatalf("wire %s", w)
	}
	if _, err := WriteExport(dir, testBuild()); err == nil {
		t.Fatal("overwrote a non-empty export")
	}
	// tamper canonical
	canon, _ := filepath.Glob(filepath.Join(dir, "canonical", "*.txt"))
	if err := os.WriteFile(canon[0], []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadExport(dir); err == nil {
		t.Fatal("tampered canonical accepted")
	}
}

func TestExportManifestRejects(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ex")
	if _, err := WriteExport(dir, testBuild()); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, ManifestName)
	good, _ := os.ReadFile(p)
	mut := map[string]string{
		"dup key":  strings.Replace(string(good), `"suite":"e1-synth"`, `"suite":"e1-synth","suite":"e1-real"`, 1),
		"unknown":  strings.Replace(string(good), `"suite"`, `"extra":1,"suite"`, 1),
		"bad hash": strings.Replace(string(good), `"snapshot_id":"snap1"`, `"snapshot_id":"snap2"`, 1) + " ",
		"abs path": strings.Replace(string(good), `"wire/`, `"/wire/`, 1),
		"dotdot":   strings.Replace(string(good), `"aliases/`, `"../aliases/`, 1),
		"wrong ss": strings.Replace(string(good), `"source_snapshot_sha256":"`, `"source_snapshot_sha256":"0`, 1),
	}
	for name, s := range mut {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		if name != "bad hash" {
			if _, err := ReadExport(dir); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
	}
	os.WriteFile(p, good, 0o644)
	if _, err := ReadExport(dir); err != nil {
		t.Fatal(err)
	}
}

func TestRunFile(t *testing.T) {
	dir := t.TempDir()
	r := RunFile{Schema: RunSchema, RunID: "r1", FreezeSHA256: sha("f"), ExportManifestSHA256: sha("e"),
		Schedule: []ScheduleEntry{{"seg1", "A", []string{"r0"}}, {"seg1", "B", []string{"r0", "r1"}}}}
	if err := WriteRun(dir, r); err != nil {
		t.Fatal(err)
	}
	if WriteRun(dir, r) == nil {
		t.Fatal("RUN.json overwritten")
	}
	got, err := ReadRun(dir)
	if err != nil || got.Matches(r) != nil {
		t.Fatal(err)
	}
	r2 := r
	r2.FreezeSHA256 = sha("0")
	if got.Matches(r2) == nil {
		t.Fatal("freeze mismatch accepted")
	}
	r3 := r
	r3.Schedule = r.Schedule[:1]
	if got.Matches(r3) == nil {
		t.Fatal("schedule mismatch accepted")
	}
	bad := r
	bad.Schedule = []ScheduleEntry{{"s", "C", []string{"r0"}}}
	if bad.Validate() == nil {
		t.Fatal("arm C accepted")
	}
	p := filepath.Join(dir, RunName)
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(b), `"run_id"`, `"run_id":"x","run_id"`, 1)), 0o644)
	if _, err := ReadRun(dir); err == nil {
		t.Fatal("duplicate key accepted")
	}
}

func started(task, att string) AttemptStarted {
	return AttemptStarted{TaskID: task, AttemptID: att, Arm: "A", ReplicateID: "r0", SegmentID: "seg1", BackendProfileID: "p",
		ConfigSHA256: sha("1"), RequestSHA256: sha("2"), Fingerprint: sha("3"), StartedAt: "2026-11-08T00:00:00Z"}
}

func finished(att string, st runner.Status) AttemptFinished {
	f := AttemptFinished{AttemptID: att, Status: st, Provider: "openai", Model: "m", RunnerUsage: runner.Usage{AdapterAttempts: 1, Cost: runner.Cost{Source: runner.CostUnknown}},
		Cost: CostRecord{PriceTableSHA256: sha("9")}}
	if st != runner.StatusOK {
		f.ErrorCode = "transport"
	}
	return f
}

// writeBundle publishes an ok attempt's files and returns its finished row.
func writeBundle(t *testing.T, dir, task, att string, n int) AttemptFinished {
	t.Helper()
	var recs []Record
	var prov []Provenance
	for i := 0; i < n; i++ {
		u, _ := UnitID(task, i)
		recs = append(recs, Record{UnitID: u, TaskID: task, AttemptID: att, RecordIndex: i, Arm: "A", ReplicateID: "r0", SnapshotID: "s",
			ContextID: "c", SegmentID: "seg1", Text: "t", Basis: "reported", RecordKind: "fact", Subject: "s", Attribution: "user",
			Citations: []model.SpanRef{{EventID: "e1", Revision: 1, PartIndex: 0, Start: 0, End: 5}}})
		prov = append(prov, Provenance{UnitID: u, AttemptID: att, CitationIndex: 0, OriginalSourceIndices: []int{0}, Alias: "a",
			QuoteSHA256: SHA256Hex([]byte("q")), Quote: "q"})
	}
	rb, err := EncodeRecords(recs)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := EncodeProvenance(prov)
	if err != nil {
		t.Fatal(err)
	}
	ob := []byte(`{"records":[]}`)
	d := AttemptDir(att)
	for name, b := range map[string][]byte{"output.json": ob, "records.jsonl": rb, "provenance.jsonl": pb} {
		if err := WriteFileSync(filepath.Join(dir, d, name), b); err != nil {
			t.Fatal(err)
		}
	}
	f := finished(att, runner.StatusOK)
	f.Result = &AttemptResult{OutputRef: d + "/output.json", OutputSHA256: SHA256Hex(ob), RecordsRef: d + "/records.jsonl", RecordsSHA256: SHA256Hex(rb),
		ProvenanceRef: d + "/provenance.jsonl", ProvenanceSHA256: SHA256Hex(pb), Admitted: n}
	return f
}

func TestJournalReplayAndBundle(t *testing.T) {
	dir := t.TempDir()
	task := sha("a")
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenJournal(dir); err == nil {
		t.Fatal("second writer allowed")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(j.AppendStarted(started(task, "a1")))
	must(j.AppendFinished(finished("a1", runner.StatusFailed)))
	must(j.AppendStarted(started(task, "a2")))
	ok := writeBundle(t, dir, task, "a2", 2)
	must(j.AppendFinished(ok))
	must(j.AppendStarted(started(sha("b"), "b1"))) // dangling
	j.Close()
	st, err := ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tasks[task].Accepted != "a2" || len(st.Tasks[task].Started) != 2 || len(st.Dangling()) != 1 || st.Dangling()[0].AttemptID != "b1" {
		t.Fatalf("%+v", st)
	}
	b, err := st.LoadAccepted(dir, task)
	if err != nil || len(b.Records) != 2 || len(b.Provenance) != 2 {
		t.Fatal(err)
	}
	// tamper a published file
	os.WriteFile(filepath.Join(dir, "attempts/a2/records.jsonl"), []byte("x\n"), 0o644)
	if _, err := st.LoadAccepted(dir, task); err == nil {
		t.Fatal("tampered bundle accepted")
	}
	// ref outside the attempt dir
	bad := ok
	r := *ok.Result
	r.RecordsRef = "attempts/other/records.jsonl"
	bad.Result = &r
	if _, err := LoadAttemptBundle(dir, st.Attempts["a2"], bad); err == nil {
		t.Fatal("foreign ref accepted")
	}
}

func TestJournalConflicts(t *testing.T) {
	task := sha("a")
	line := func(v any) string { b, _ := JSONLine(v); return string(b) }
	s := func(att string) string {
		x := started(task, att)
		x.Schema, x.Type = JournalSchema, TypeAttemptStarted
		return line(x)
	}
	f := func(att string, st runner.Status) string {
		x := finished(att, st)
		x.Schema, x.Type = JournalSchema, TypeAttemptFinished
		if st == runner.StatusOK {
			x.Result = &AttemptResult{OutputRef: "attempts/" + att + "/o", OutputSHA256: sha("1"), RecordsRef: "attempts/" + att + "/r", RecordsSHA256: sha("1"),
				ProvenanceRef: "attempts/" + att + "/p", ProvenanceSHA256: sha("1"), Rejected: []Rejection{}}
		}
		return line(x)
	}
	cases := map[string]string{
		"two ok":             s("a") + f("a", runner.StatusOK) + s("b") + f("b", runner.StatusOK),
		"double terminal":    s("a") + f("a", runner.StatusFailed) + f("a", runner.StatusUnknown),
		"finish no start":    f("a", runner.StatusFailed),
		"duplicate start":    s("a") + s("a"),
		"garbage line":       s("a") + "{\"type\":\"nope\"}\n",
		"duplicate key":      s("a")[:len(s("a"))-2] + ",\"arm\":\"B\"}\n",
		"empty line":         s("a") + "\n",
		"non-ok with result": s("a") + strings.Replace(f("a", runner.StatusFailed), `"result":null`, `"result":{}`, 1),
	}
	for name, content := range cases {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, JournalName), []byte(content), 0o644)
		if _, err := ReadJournal(dir); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// ok after failed is fine
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, JournalName), []byte(s("a")+f("a", runner.StatusFailed)+s("b")+f("b", runner.StatusOK)), 0o644)
	if st, err := ReadJournal(dir); err != nil || st.Tasks[task].Accepted != "b" {
		t.Fatal(err)
	}
}

func TestJournalTornTail(t *testing.T) {
	dir := t.TempDir()
	task := sha("a")
	j, _ := OpenJournal(dir)
	j.AppendStarted(started(task, "a1"))
	j.Close()
	p := filepath.Join(dir, JournalName)
	good, _ := os.ReadFile(p)
	frag := `{"schema":"e1-extraction-journal/2","type":"attempt_fin`
	os.WriteFile(p, append(good, frag...), 0o644)
	st, err := ReadJournal(dir)
	if err != nil || st.Torn == nil || st.Torn.Length != len(frag) || st.Torn.Offset != int64(len(good)) || len(st.Dangling()) != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	j2, err := OpenJournal(dir)
	if err != nil || j2.Repaired == nil || j2.Repaired.Length != len(frag) || j2.Repaired.SHA256 != SHA256Hex([]byte(frag)) {
		t.Fatalf("%+v %v", j2, err)
	}
	after, _ := os.ReadFile(p)
	if string(after) != string(good) {
		t.Fatal("not truncated to the last full line")
	}
	if err := j2.AppendStarted(started(task, "a2")); err != nil { // appends continue through the same handle
		t.Fatal(err)
	}
	j2.Close()
	diag, _ := os.ReadFile(filepath.Join(dir, DiagName))
	if !strings.Contains(string(diag), "journal_tail_repaired") || strings.Contains(string(diag), "attempt_fin") {
		t.Fatalf("diag %s", diag)
	}
	if j3, err := OpenJournal(dir); err != nil || j3.Repaired != nil {
		t.Fatal("second open should repair nothing")
	}
	os.WriteFile(p, good, 0o600)
	// complete-but-invalid last line is an error, not a torn tail
	os.WriteFile(p, append(good, "{bad}\n"...), 0o644)
	if _, err := ReadJournal(dir); err == nil {
		t.Fatal("bad complete line accepted")
	}
}

func goodRecord() Record {
	task := sha("a")
	u, _ := UnitID(task, 0)
	return Record{UnitID: u, TaskID: task, AttemptID: "a1", Arm: "A", ReplicateID: "r0", SnapshotID: "s", ContextID: "c", SegmentID: "seg",
		Text: "t", Basis: "inferred", RecordKind: "fact", Subject: "s", Attribution: "user", Citations: []model.SpanRef{{EventID: "e", Revision: 1, PartIndex: 0, Start: 1, End: 3}}, Flags: []string{FlagInferenceSourceCount}}
}

func TestRecords(t *testing.T) {
	r := goodRecord()
	d := "2026-02-30"
	rb := r
	rb.ValidFrom = &d
	if _, err := EncodeRecords([]Record{rb}); err == nil {
		t.Fatal("2026-02-30 accepted")
	}
	for _, d := range []string{"2026-02-28", "2026-03-02T10:15:00Z", "2026-03-02T10:15:00+02:00"} {
		if !ValidDate(d) {
			t.Errorf("%s rejected", d)
		}
	}
	for _, d := range []string{"2026-2-8", "20260208", "tomorrow", "2026-03-02 10:15", "2026-13-01", ""} {
		if ValidDate(d) {
			t.Errorf("%q accepted", d)
		}
	}
	b, err := EncodeRecords([]Record{r})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadRecords(b)
	if err != nil || len(got) != 1 || got[0].Flags[0] != FlagInferenceSourceCount {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"valid_from":null`) || strings.Contains(string(b), "quote") {
		t.Fatalf("%s", b)
	}
	mutate := map[string]string{
		"sources field":    strings.Replace(string(b), `"citations"`, `"sources":[],"citations"`, 1),
		"bad unit":         strings.Replace(string(b), r.UnitID, sha("0"), 1),
		"dup citation":     strings.Replace(string(b), `"citations":[{"event_id":"e","revision":1,"part_index":0,"utf8_start":1,"utf8_end":3}]`, `"citations":[{"event_id":"e","revision":1,"part_index":0,"utf8_start":1,"utf8_end":3},{"event_id":"e","revision":1,"part_index":0,"utf8_start":1,"utf8_end":3}]`, 1),
		"empty range":      strings.Replace(string(b), `"utf8_end":3`, `"utf8_end":1`, 1),
		"unknown flag":     strings.Replace(string(b), FlagInferenceSourceCount, "other", 1),
		"bad basis":        strings.Replace(string(b), `"inferred"`, `"guessed"`, 1),
		"missing nullable": strings.Replace(string(b), `"valid_from":null,`, ``, 1),
		"dup record idx":   string(b) + string(b),
	}
	for name, s := range mutate {
		if _, err := ReadRecords([]byte(s)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	p := Provenance{UnitID: r.UnitID, AttemptID: "a1", Alias: "x", OriginalSourceIndices: []int{0, 1}, Quote: "q", QuoteSHA256: SHA256Hex([]byte("q"))}
	pb, err := EncodeProvenance([]Provenance{p})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProvenance(pb); err != nil {
		t.Fatal(err)
	}
	p.QuoteSHA256 = sha("0")
	if _, err := EncodeProvenance([]Provenance{p}); err == nil {
		t.Fatal("bad quote hash accepted")
	}
	if _, err := ReadProvenance(append(pb, pb...)); err == nil {
		t.Fatal("duplicate provenance key accepted")
	}
}

func TestMoney(t *testing.T) {
	for in, want := range map[string]string{"0": "0", "0.50": "0.5", "12.000001": "12.000001", "99.123456789012": "99.123456789012"} {
		m, err := ParseMoney(in)
		if err != nil || m.String() != want {
			t.Errorf("%s -> %v %v", in, m, err)
		}
	}
	for _, in := range []string{"", "-1", "1e3", "01", "1.", ".5", "1.1234567890123", "1000000", "abc"} {
		if _, err := ParseMoney(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	if _, err := maxMoney.Add(1); err == nil {
		t.Fatal("overflow undetected")
	}
}

func loadTable(t *testing.T) (*PriceTable, string) {
	t.Helper()
	raw, err := os.ReadFile("../extract/testdata/price-table.json")
	if err != nil {
		t.Fatal(err)
	}
	pt, h, err := ReadPriceTable(raw)
	if err != nil {
		t.Fatal(err)
	}
	return pt, h
}

func i64(v int64) *int64 { return &v }

func TestPriceTableAndCost(t *testing.T) {
	pt, h := loadTable(t)
	if len(pt.Models) != 5 {
		t.Fatal(len(pt.Models))
	}
	// luna: input 0.10, cached 0.01, output 0.50 per 1M
	u := runner.Usage{AdapterAttempts: 1, InputTokens: i64(1000), CacheReadTokens: i64(400), CacheWriteTokens: i64(0), OutputTokens: i64(200), ReasoningTokens: i64(150), Cost: runner.Cost{Source: runner.CostUnknown}}
	c := DeriveCost(pt, h, "openai/gpt-6-luna", u)
	// (600*0.10 + 400*0.01 + 200*0.50) / 1e6 = (60+4+100)/1e6 = 0.000164 ; reasoning not added again
	if c.DerivedUSD == nil || *c.DerivedUSD != "0.000164" || c.BillableBuckets.InputTokens != 600 || c.UnknownReason != nil {
		t.Fatalf("%+v", c)
	}
	if m, ok := c.Known(); !ok || m.String() != "0.000164" {
		t.Fatal(m, ok)
	}
	// long-context tier
	u.InputTokens = i64(300000)
	u.CacheReadTokens = i64(0)
	c = DeriveCost(pt, h, "openai/gpt-6-luna", u)
	if c.BillableBuckets.Tier != "long_context" || *c.DerivedUSD != "0.06015" { // 300000*0.20 + 200*0.75 = 60150 -> /1e6
		t.Fatalf("%+v %v", c.BillableBuckets, *c.DerivedUSD)
	}
	// unknowns stay null, no invented zero
	for name, uu := range map[string]runner.Usage{
		"no input":  {AdapterAttempts: 1, OutputTokens: i64(1), CacheReadTokens: i64(0)},
		"no cached": {AdapterAttempts: 1, InputTokens: i64(1), OutputTokens: i64(1)},
		"cache>in":  {AdapterAttempts: 1, InputTokens: i64(1), CacheReadTokens: i64(5), OutputTokens: i64(1)},
		"write":     {AdapterAttempts: 1, InputTokens: i64(1), CacheReadTokens: i64(0), CacheWriteTokens: i64(5), OutputTokens: i64(1)},
	} {
		if c := DeriveCost(pt, h, "openai/gpt-6-luna", uu); c.DerivedUSD != nil || c.UnknownReason == nil {
			t.Errorf("%s: %+v", name, c)
		}
		if _, ok := DeriveCost(pt, h, "openai/gpt-6-luna", uu).Known(); ok {
			t.Errorf("%s known", name)
		}
	}
	if c := DeriveCost(pt, h, "openai/unlisted", u); c.DerivedUSD != nil {
		t.Fatal("unlisted model priced")
	}
	// provider reported cost wins in Known and is kept apart from derived
	amt := "0.0002"
	u.Cost = runner.Cost{Amount: &amt, Currency: "USD", Source: runner.CostReported}
	c = DeriveCost(pt, h, "openai/gpt-6-luna", u)
	if m, _ := c.Known(); c.ProviderReportedUSD == nil || m.String() != "0.0002" || c.DerivedUSD == nil {
		t.Fatalf("%+v", c)
	}
	// anthropic: InputTokens is the total including cache read/write
	ua := runner.Usage{AdapterAttempts: 1, InputTokens: i64(2000), CacheReadTokens: i64(1000), CacheWriteTokens: i64(0), OutputTokens: i64(1000)}
	c = DeriveCost(pt, h, "anthropic/claude-haiku-5-5", ua) // 1000*.10+1000*.01+1000*.50 = 610 -> 0.00061
	if c.DerivedUSD == nil || *c.DerivedUSD != "0.00061" {
		t.Fatalf("%+v", c)
	}
	// worst case: input bound crosses the threshold -> long tier
	w, err := pt.WorstCase("openai/gpt-6-luna", 272000, 1000)
	if err != nil || w.String() != "0.0345" {
		t.Fatalf("%v %v", w, err)
	}
	w2, _ := pt.WorstCase("openai/gpt-6-luna", 272001, 1000)
	if w2.String() != "0.06875025" {
		t.Fatal("long tier not selected")
	}
	if _, err := pt.WorstCase("nope/x", 1, 1); err == nil {
		t.Fatal("unlisted worst case")
	}
}

func TestPriceTableStrict(t *testing.T) {
	raw, _ := os.ReadFile("../extract/testdata/price-table.json")
	bad := map[string]string{
		"exponent": strings.Replace(string(raw), `"input": 0.1,`, `"input": 1e-1,`, 1),
		"7 digits": strings.Replace(string(raw), `"input": 0.1,`, `"input": 0.1234567,`, 1),
		"unknown":  strings.Replace(string(raw), `"retrieved_at"`, `"zzz": 1, "retrieved_at"`, 1),
		"dup":      strings.Replace(string(raw), `"currency": "USD",`, `"currency": "USD", "currency": "USD",`, 1),
		"currency": strings.Replace(string(raw), `"currency": "USD"`, `"currency": "EUR"`, 1),
		"negative": strings.Replace(string(raw), `"input": 0.1,`, `"input": -0.1,`, 1),
	}
	for name, s := range bad {
		if _, _, err := ReadPriceTable([]byte(s)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func res(id, stage string, amt string) Reservation {
	rid, _ := ReservationID("run", id)
	return Reservation{ReservationID: rid, Stage: stage, Provider: "openai", Model: "m", RunID: "run", AttemptID: id, Amount: MustMoney(amt)}
}

func TestLedgerBasics(t *testing.T) {
	l := OpenLedger(filepath.Join(t.TempDir(), "ledger.jsonl"))
	ceil := MustMoney("1")
	if err := l.Reserve(res("a", "w2", "0.6"), ceil); err != nil {
		t.Fatal(err)
	}
	if err := l.Reserve(res("b", "w2", "0.5"), ceil); !errors.Is(err, ErrCeiling) {
		t.Fatalf("want ceiling, got %v", err)
	}
	if err := l.Reserve(res("a", "w2", "0.1"), ceil); err == nil {
		t.Fatal("duplicate open reservation accepted")
	}
	ra, _ := ReservationID("run", "a")
	if err := l.Settle(ra, MustMoney("0.1")); err != nil {
		t.Fatal(err)
	}
	if err := l.Settle(ra, MustMoney("0.1")); err == nil {
		t.Fatal("double settle")
	}
	if err := l.Reserve(res("b", "w3", "0.9"), ceil); err != nil { // 0.1 settled + 0.9 = exactly the ceiling
		t.Fatal(err)
	}
	if err := l.Reserve(res("c", "w3", "0.000001"), ceil); !errors.Is(err, ErrCeiling) {
		t.Fatal("over ceiling by 1 micro-dollar accepted")
	}
	// unknown outcome: no settle/release -> reservation stays and keeps blocking
	tot, _ := l.Totals()
	if tot.Settled.String() != "0.1" || tot.Open.String() != "0.9" || tot.OpenCount != 1 || tot.ByStage["w3"].Open.String() != "0.9" || tot.ByStage["w2"].Settled.String() != "0.1" {
		t.Fatalf("%+v", tot)
	}
	rb, _ := ReservationID("run", "b")
	if err := l.Release(rb); err != nil {
		t.Fatal(err)
	}
	if err := l.Reserve(res("c", "w3", "0.9"), ceil); err != nil {
		t.Fatal(err)
	}
	// torn tail is dropped, earlier rows survive
	f, _ := os.OpenFile(l.Path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"schema":"e1-budget-led`)
	f.Close()
	if tot, err := l.Totals(); err != nil || tot.Open.String() != "0.9" {
		t.Fatalf("%+v %v", tot, err)
	}
	// strict: unknown field
	os.WriteFile(l.Path, []byte(`{"schema":"e1-budget-ledger/1","extra":1}`+"\n"), 0o644)
	if _, err := l.Totals(); err == nil {
		t.Fatal("bad ledger accepted")
	}
}

func TestLedgerGoroutines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	ceil := MustMoney("1")
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			l := OpenLedger(path)
			for i := 0; i < 50; i++ {
				id := string(rune('a'+g)) + strings.Repeat("x", i)
				if l.Reserve(res(id, "w2", "0.07"), ceil) == nil {
					mu.Lock()
					ok++
					mu.Unlock()
				}
			}
		}(g)
	}
	wg.Wait()
	tot, _ := OpenLedger(path).Totals()
	if ok != 14 || tot.Open.String() != "0.98" { // floor(1/0.07) = 14
		t.Fatalf("ok=%d open=%s", ok, tot.Open)
	}
}

func TestLedgerProcesses(t *testing.T) {
	if os.Getenv("E1_LEDGER_CHILD") != "" {
		l := OpenLedger(os.Getenv("E1_LEDGER_CHILD"))
		for i := 0; i < 40; i++ {
			l.Reserve(res(os.Getenv("E1_LEDGER_TAG")+strings.Repeat("y", i), "w2", "0.07"), MustMoney("1"))
		}
		return
	}
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	var cmds []*exec.Cmd
	for _, tag := range []string{"p", "q", "r"} {
		c := exec.Command(os.Args[0], "-test.run=^TestLedgerProcesses$")
		c.Env = append(os.Environ(), "E1_LEDGER_CHILD="+path, "E1_LEDGER_TAG="+tag)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, c)
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	tot, err := OpenLedger(path).Totals()
	if err != nil || tot.OpenCount != 14 || tot.Open.String() != "0.98" {
		t.Fatalf("%+v %v", tot, err)
	}
}

func TestCheckCeilingPure(t *testing.T) {
	tot := Totals{Settled: MustMoney("40"), Open: MustMoney("50")}
	if CheckCeiling(tot, MustMoney("10"), MustMoney("100")) != nil {
		t.Fatal("exact fit rejected")
	}
	if !errors.Is(CheckCeiling(tot, MustMoney("10.000001"), MustMoney("100")), ErrCeiling) {
		t.Fatal("overspend accepted")
	}
}

var _ = json.Marshal

func TestLedgerSubscription(t *testing.T) {
	l := OpenLedger(filepath.Join(t.TempDir(), "ledger.jsonl"))
	ceil := MustMoney("1")
	sub := func(id string) Reservation {
		r := res(id, "w2", "0")
		r.Provider, r.Model = "anthropic", "claude-haiku-5-5"
		return r
	}
	if err := l.Reserve(res("m", "w2", "0.9"), ceil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2"} {
		if err := l.StartSubscriptionCall(sub(id), 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.StartSubscriptionCall(sub("s1"), 3); err == nil {
		t.Fatal("duplicate call id accepted")
	}
	if err := l.StartSubscriptionCall(sub("s3"), 3); err != nil {
		t.Fatal(err)
	}
	if err := l.StartSubscriptionCall(sub("s4"), 3); !errors.Is(err, ErrCallCap) {
		t.Fatalf("cap: %v", err)
	}
	r1, _ := ReservationID("run", "s1")
	r2, _ := ReservationID("run", "s2")
	eq := MustMoney("0.01")
	if err := l.FinishSubscriptionCall(r1, SubscriptionUsage{InputTokens: i64(100), OutputTokens: i64(20), CLIEquivalentUSD: &eq}); err != nil {
		t.Fatal(err)
	}
	if err := l.FinishSubscriptionCall(r1, SubscriptionUsage{}); err == nil {
		t.Fatal("double finish")
	}
	if err := l.FinishSubscriptionCall(r2, SubscriptionUsage{}); err != nil {
		t.Fatal(err)
	}
	tot, err := l.Totals()
	if err != nil {
		t.Fatal(err)
	}
	s := tot.Subscription
	if s.Calls != 3 || s.InputTokens != 100 || s.OutputTokens != 20 || s.TokenUnknownCalls != 2 || s.CLIEquivalentKnown.String() != "0.01" || s.CLIEquivalentUnknownCalls != 2 {
		t.Fatalf("%+v", s)
	}
	if tot.Settled != 0 || tot.Open.String() != "0.9" || tot.OpenCount != 1 {
		t.Fatalf("subscription leaked into USD totals: %+v", tot)
	}
	if err := l.Reserve(res("m2", "w2", "0.100001"), ceil); !errors.Is(err, ErrCeiling) {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(l.Path)
	if !strings.Contains(string(raw), `"billing":"subscription","amount_usd":null`) {
		t.Fatalf("subscription rows must carry null money: %s", raw)
	}
	bad := strings.Replace(string(raw), `"amount_usd":null`, `"amount_usd":"0"`, 1)
	os.WriteFile(l.Path, []byte(bad), 0o644)
	if _, err := l.Totals(); err == nil {
		t.Fatal("subscription row with USD accepted")
	}
}

func TestOpenAICacheWriteZeroKnownNilUnknown(t *testing.T) {
	pt, h := loadTable(t)
	u := runner.Usage{AdapterAttempts: 1, InputTokens: i64(10), CacheReadTokens: i64(0), CacheWriteTokens: i64(0), OutputTokens: i64(10)}
	if c := DeriveCost(pt, h, "openai/gpt-6-luna", u); c.DerivedUSD == nil {
		t.Fatalf("%+v", c)
	}
	u.CacheWriteTokens = nil // a needed term is null: unknown, never zero
	if c := DeriveCost(pt, h, "openai/gpt-6-luna", u); c.DerivedUSD != nil {
		t.Fatalf("%+v", c)
	}
}
