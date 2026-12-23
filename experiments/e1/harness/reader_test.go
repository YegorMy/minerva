package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/extract"
	"github.com/YegorMy/minerva/experiments/e1/internal/worktest"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/runner"
)

func mustWrite(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := artifact.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type fixtureEvent struct {
	id, text string
	part     int
}

func writeSnapshot(t *testing.T, dir string, keepSecond bool) {
	t.Helper()
	b := artifact.ExportBuild{Suite: artifact.SuiteSynth, SnapshotID: "s1",
		InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: extract.FrozenInputFormatSHA256}}
	groups := [][]fixtureEvent{{{"e1", "Красный мост.", 2}}, {{"e3", "Different context.", 0}}}
	if keepSecond {
		groups[0] = append(groups[0], fixtureEvent{"e2", "Второй факт.", 0})
	}
	for i, es := range groups {
		id := []string{"c1", "c2"}[i]
		c := artifact.ContextBuild{ContextID: id, FamilyID: "f1"}
		s := artifact.SegmentBuild{SegmentID: id, Canonical: map[string][]byte{}}
		wire := artifact.WireConversation{ConversationID: id, ContextID: id}
		for _, e := range es {
			h := artifact.SHA256Hex([]byte(e.text))
			s.Canonical[h] = []byte(e.text)
			s.Aliases = append(s.Aliases, artifact.Alias{Alias: e.id, EventID: e.id, Revision: 1,
				PartIndex: e.part, SliceEnd: len(e.text), CanonicalTextSHA256: h})
			wire.Events = append(wire.Events, artifact.WireEvent{EventID: e.id, Role: "user", Text: e.text})
		}
		var err error
		s.WireInput, err = artifact.MarshalWire(wire)
		if err != nil {
			t.Fatal(err)
		}
		c.Segments = []artifact.SegmentBuild{s}
		b.Contexts = append(b.Contexts, c)
	}
	if _, err := artifact.WriteExport(dir, b); err != nil {
		t.Fatal(err)
	}
}

type readerBackend struct{}

func (readerBackend) Profile() runner.Profile {
	return runner.Profile{Kind: "openai-compatible", BaseURL: "https://api.openai.com/v1", Model: "gpt-6-luna",
		ModelRevision: "test", JSONSchemaMode: runner.SchemaModeNone, MaxOutputTokens: 1000, AdapterVersion: "fake"}
}

func (readerBackend) Generate(_ context.Context, req runner.Request) runner.Completion {
	response := `{"records":[]}`
	if strings.Contains(req.Input, `"c1"`) {
		response = `{"records":[
		{"text":"Bridge fact","basis":"reported","record_kind":"fact","subject":"bridge","attribution":"user","scope":"","valid_from":null,"valid_to":null,"sources":[{"event_id":"e1","quote":"мост"}]},
		{"text":"Connection","basis":"inferred","record_kind":"fact","subject":"bridge","attribution":"user","scope":"","valid_from":null,"valid_to":null,"sources":[{"event_id":"e1","quote":"мост"},{"event_id":"e2","quote":"факт"}]},
		{"text":"Flagged inference","basis":"inferred","record_kind":"fact","subject":"bridge","attribution":"user","scope":"","valid_from":null,"valid_to":null,"sources":[{"event_id":"e1","quote":"мост"}]}
		]}`
	}
	one, in, out, zero := int64(1), int64(100), int64(10), int64(0)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(response), Usage: runner.Usage{
		ProviderRequests: &one, InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero}}
}

func readerFixture(t *testing.T) ReadArmOptions {
	t.Helper()
	d := t.TempDir()
	ex := filepath.Join(d, "export")
	writeSnapshot(t, ex, true)
	ref := func(name string) extract.FileRef {
		p, err := filepath.Abs(filepath.Join("..", "extract", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return extract.FileRef{Path: p, SHA256: artifact.SHA256Hex(b)}
	}
	settings := []byte(`{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"gpt-6-luna","model_revision":"test","max_output_tokens":1000,"schema_mode":"none"}`)
	sp := filepath.Join(d, "settings.json")
	mustWrite(t, sp, settings)
	f := extract.Freeze{FinancialProtocol: artifact.FinancialProtocol, Schema: extract.FreezeSchema, Stage: "test", PriceKey: "openai/gpt-6-luna", BackendProfileID: "test",
		RunnerSettings: extract.FileRef{Path: sp, SHA256: artifact.SHA256Hex(settings)},
		Prompts:        extract.Prompts{Common: ref("frozen/common.txt"), ArmA: ref("frozen/prompt-A.txt"), ArmB: ref("frozen/prompt-B.txt")},
		ResponseSchema: ref("frozen/schema.json"), InputFormat: ref("frozen/input-format.md"),
		AttemptPolicy: extract.AttemptPolicy{MaxAttemptsPerTask: 1}, Limits: extract.CallLimits{TimeoutMS: 1000, MaxOutputTokens: 1000},
		Replication: []extract.Replication{{SegmentID: "c1", ReplicateIDs: []string{"r0", "r1"}}},
		PriceTable:  ref("price-table.json"), Budget: extract.Budget{CeilingUSD: "10"}}
	fp := filepath.Join(d, "freeze.json")
	mustWrite(t, fp, mustJSON(t, f))
	o := ReadArmOptions{RunDir: filepath.Join(d, "run"), ExportDir: ex, FreezePath: fp, Arm: "A", ExpectedProfile: readerBackend{}.Profile()}
	if _, err := extract.Run(context.Background(), extract.Options{ExportDir: ex, RunDir: o.RunDir, FreezePath: fp,
		Arm: "A", Backend: readerBackend{}, Concurrency: 1}); err != nil {
		t.Fatal(err)
	}
	var err error
	o.Current, err = OpenSnapshot(ex)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestReadArmAdmissionVisibilityAndEmptyResult(t *testing.T) {
	o := readerFixture(t)
	c, err := ReadArm(o)
	if err != nil {
		t.Fatal(err)
	}
	units, err := c.Select([]string{"c1", "c2"}, "r0")
	if err != nil || len(units) != 3 {
		t.Fatalf("units=%d err=%v", len(units), err)
	}
	empty, err := c.Select([]string{"c2"}, "r0")
	if err != nil || len(empty) != 0 {
		t.Fatalf("accepted empty: %v %v", empty, err)
	}
	if _, err := c.Select([]string{"c1", "c2"}, "r1"); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("missing repeat: %v", err)
	}
	repeat, err := c.Select([]string{"c1"}, "r1")
	if err != nil || len(repeat) != 3 {
		t.Fatalf("repeat: %v", err)
	}
	if repeat[0].ID == units[0].ID {
		t.Fatal("repeat reused main units")
	}
	deleted := filepath.Join(t.TempDir(), "export")
	writeSnapshot(t, deleted, false)
	o.Current, err = OpenSnapshot(deleted)
	if err != nil {
		t.Fatal(err)
	}
	c, err = ReadArm(o)
	if err != nil {
		t.Fatal(err)
	}
	units, err = c.Select([]string{"c1"}, "r0")
	if err != nil || len(units) != 2 {
		t.Fatalf("whole-unit deletion: units=%d err=%v", len(units), err)
	}
	flags := 0
	for _, u := range units {
		if u.Text == "Connection" {
			t.Fatal("partially retained deleted multi-source unit")
		}
		flags += len(u.Derived.Flags)
	}
	if flags != 1 {
		t.Fatal("lost observational inference flag")
	}
	dropped := 0
	for _, task := range c.Tasks {
		dropped += len(task.DroppedUnavailableIDs)
	}
	if dropped != 2 {
		t.Fatalf("main and repeat deletion count=%d", dropped)
	}
}

func TestReadArmRefusesTamperedRecordsEvenWithUpdatedHash(t *testing.T) {
	o := readerFixture(t)
	st, err := artifact.ReadJournal(o.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	var changed artifact.AttemptFinished
	for _, state := range st.Tasks {
		f := state.Finished[state.Accepted]
		if f.Result.Admitted == 0 {
			continue
		}
		bundle, err := st.LoadAccepted(o.RunDir, state.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		bundle.Records[0].Text = "Injected memory unsupported by output"
		b, err := artifact.EncodeRecords(bundle.Records)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(o.RunDir, f.Result.RecordsRef), b)
		f.Result.RecordsSHA256 = artifact.SHA256Hex(b)
		changed = f
		break
	}
	b := worktest.Rows(t, o.RunDir)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i, line := range lines {
		var h struct{ Type, AttemptID string }
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		json.Unmarshal(m["type"], &h.Type)
		json.Unmarshal(m["attempt_id"], &h.AttemptID)
		if h.Type == artifact.TypeAttemptFinished && h.AttemptID == changed.AttemptID {
			lines[i] = string(mustJSON(t, changed))
		}
	}
	worktest.Rewrite(t, o.RunDir, []byte(strings.Join(lines, "\n")+"\n"))
	if _, err := ReadArm(o); err == nil {
		t.Fatal("rehashing records bypassed admission")
	}
}

func TestReadArmMixedHistoryIsNotRepairedOrIndexed(t *testing.T) {
	o := readerFixture(t)
	p := filepath.Join(o.RunDir, artifact.JournalName)
	b := []byte(`{"type":"attempt_started"`)
	mustWrite(t, p, b)
	if _, err := ReadArm(o); err == nil {
		t.Fatal("mixed histories read")
	}
	after, _ := os.ReadFile(p)
	if string(after) != string(b) {
		t.Fatal("reader repaired archive")
	}
}

func TestSelectRequiresAllSegmentsAndExactReplicate(t *testing.T) {
	c := ArmCorpus{currentContexts: map[string]bool{"c": true}, Tasks: []ReadTask{
		{ContextID: "c", SegmentID: "s1", ReplicateID: "r0", Status: "ok"},
		{ContextID: "c", SegmentID: "s2", ReplicateID: "r0", Status: "failed"},
	}}
	if _, err := c.Select([]string{"c"}, "r0"); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("partial context: %v", err)
	}
	c.Tasks[1].Status = "ok"
	c.Tasks[1].ReplicateID = "r1"
	if _, err := c.Select([]string{"c"}, "r0"); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("fallback replicate: %v", err)
	}
	if _, err := c.Select([]string{"absent"}, "r0"); !errors.Is(err, ErrContextUnavailable) {
		t.Fatalf("absent: %v", err)
	}
}

func TestRawUnitsAndSpanScope(t *testing.T) {
	o := readerFixture(t)
	units, err := o.Current.RawUnits(context.Background(), []string{"c1"}, retrieval.DefaultProjection())
	if err != nil || len(units) != 2 {
		t.Fatalf("raw units=%d err=%v", len(units), err)
	}
	for _, u := range units {
		if u.Derived != nil {
			t.Fatal("raw C got derived metadata")
		}
		ref := u.Sources[0]
		b, ok := o.Current.span(ref, "c1")
		if !ok || string(b) != u.Text {
			t.Fatal("raw span differs from source")
		}
		if _, ok := o.Current.span(ref, "c2"); ok {
			t.Fatal("cross-context source admitted")
		}
		if ref.EventID == "e1" {
			if ref.PartIndex != 2 {
				t.Fatal("lost original part index")
			}
			ref.Start = 1
			if _, ok := o.Current.span(ref, "c1"); ok {
				t.Fatal("mid-rune span admitted")
			}
		}
	}
	if _, err := o.Current.RawUnits(context.Background(), []string{"absent"}, retrieval.DefaultProjection()); err == nil {
		t.Fatal("missing context silently empty")
	}
	// A canonical file may include bytes outside exported aliases: C must not expose them.
	o.Current.parts[partKey{"e1", 1, 2}].ranges["c1"] = [][2]int{{0, 4}}
	if _, err := o.Current.RawUnits(context.Background(), []string{"c1"}, retrieval.DefaultProjection()); err == nil {
		t.Fatal("partial export exposed whole canonical part")
	}
}

func TestReadArmRejectsWrongRunBinding(t *testing.T) {
	o := readerFixture(t)
	run, err := artifact.ReadRun(o.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	run.ExportManifestSHA256 = strings.Repeat("0", 64)
	mustWrite(t, filepath.Join(o.RunDir, artifact.RunName), mustJSON(t, run))
	if _, err := ReadArm(o); err == nil {
		t.Fatal("foreign export accepted")
	}
}
