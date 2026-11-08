package pilotrun

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/extract"
	"aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
)

// The no-model preflight: a synthetic benchmark root, plan, private map, price table, settings,
// freezes and ledger are written to a temp dir, the REAL manifest writer builds lme-pilot/1 from
// them and the REAL LoadEnv admits it. No model, network or credential is involved; the hosted
// backend is only constructed (a synthetic variable name stands in for the key variable).

type preflight struct {
	root                string
	inputs, cfg, mfile  string
	public, private     string
	ledger, runRoot     string
	questions, plan, pm string
	settings            map[string]string
	freezes             map[string]map[string]string
	inputsDoc           ManifestInputs
}

const pfKeyEnv = "LME_PREFLIGHT_SYNTH_KEY"

func pfWrite(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func pfJSON(t *testing.T, path string, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	pfWrite(t, path, append(b, '\n'))
	return append(b, '\n')
}

func newPreflight(t *testing.T) *preflight {
	t.Helper()
	t.Setenv(pfKeyEnv, "synthetic-not-a-key")
	buildPinFn = func() (pilot.BuildPin, error) {
		return pilot.BuildPin{BinarySHA256: strings.Repeat("b", 64), SourceRev: "synthetic-rev"}, nil
	}
	t.Cleanup(func() { buildPinFn = BuildPinOfExecutable })
	root := t.TempDir()
	p := &preflight{root: root, public: filepath.Join(root, "lme", "public"), private: filepath.Join(root, "lme", "private"),
		ledger: filepath.Join(root, filepath.FromSlash(pilot.LedgerPath)), runRoot: filepath.Join(root, "run"),
		settings: map[string]string{}, freezes: map[string]map[string]string{}}

	// ---- synthetic benchmark: 50 pilot cases + the dev case ----
	var ids, origs []string
	for i := 0; i < pilot.PilotCases; i++ {
		ids = append(ids, fmt.Sprintf("case_pilot_%02d", i))
		origs = append(origs, fmt.Sprintf("orig_pilot_%02d", i))
	}
	ids = append(ids, pilot.DevCaseID)
	bm := longmemeval.Manifest{Schema: longmemeval.ManifestSchema, Framing: longmemeval.Framing{ID: longmemeval.FramingID, SHA256: longmemeval.FramingSHA256()}, SampleIDs: ids}
	var qbuf, pbuf strings.Builder
	for i, id := range ids {
		ns, sess := "ns_"+id, "sess_"+id
		src := longmemeval.SourceNamespace{Schema: longmemeval.SourcesSchema, NamespaceID: ns, Sessions: []longmemeval.SourceSession{{ID: sess, Ordinal: 0,
			Time:  longmemeval.SessionTime{Original: "2023/05/20 (Sat) 02:21", Normal: "2023-05-20T02:21:00Z", Precision: longmemeval.PrecisionMinute, Basis: longmemeval.TimeBasisSession},
			Turns: []longmemeval.SourceTurn{{Ordinal: 0, Role: "user", Content: "my dog is Rex"}, {Ordinal: 1, Role: "assistant", Content: ""}, {Ordinal: 2, Role: "assistant", Content: "noted"}}}}}
		sb := pfJSON(t, filepath.Join(p.public, "cases", id, "sources.json"), src)
		eb := []byte(`{"synthetic":"` + id + `"}`)
		pfWrite(t, filepath.Join(p.public, "cases", id, "export", artifact.ManifestName), eb)
		ctx := longmemeval.ContextID(ns, sess)
		bm.Cases = append(bm.Cases, longmemeval.CaseBinding{CaseID: id, NamespaceID: ns, SnapshotID: "snap_" + id, SourcesPath: "cases/" + id + "/sources.json", SourcesSHA256: sha(sb),
			ExportPath: "cases/" + id + "/export", ExportManifestSHA256: sha(eb), Contexts: []longmemeval.ContextBinding{{SessionID: sess, SessionOrdinal: 0, ContextID: ctx}}})
		q, _ := json.Marshal(longmemeval.QuestionRow{Schema: longmemeval.QuestionsSchema, CaseID: id, ContextIDs: []string{ctx}, Question: "What is my dog's name?",
			QuestionDate: longmemeval.SessionTime{Original: "2023/05/30 (Tue) 10:00", Normal: "2023-05-30T10:00:00Z", Precision: longmemeval.PrecisionMinute, Basis: longmemeval.TimeBasisQuery}})
		qbuf.Write(q)
		qbuf.WriteByte('\n')
		orig := fmt.Sprintf("orig_dev_%d", i)
		if i < pilot.PilotCases {
			orig = origs[i]
		}
		pr, _ := json.Marshal(longmemeval.PrivateRow{Schema: longmemeval.PrivateMapSchema, CaseID: id, OriginalID: orig, QuestionType: "single-session-user", Answer: json.RawMessage(`"Rex"`),
			Sessions: []longmemeval.PrivateSession{{OpaqueID: sess, Ordinal: 0, ContextID: ctx, Turns: []longmemeval.TurnRef{
				{Ordinal: 0, EventID: longmemeval.EventID(ns, sess, 0), Revision: 1, HasAnswer: true}, {Ordinal: 1, OmittedEmpty: true},
				{Ordinal: 2, EventID: longmemeval.EventID(ns, sess, 2), Revision: 1}}}}})
		pbuf.Write(pr)
		pbuf.WriteByte('\n')
	}
	p.questions = filepath.Join(p.public, longmemeval.QuestionsFile)
	pfWrite(t, p.questions, []byte(qbuf.String()))
	bm.Artifacts = []longmemeval.ArtifactHash{{Path: longmemeval.QuestionsFile, Kind: "questions", SHA256: sha([]byte(qbuf.String()))}}
	p.pm = filepath.Join(p.private, "private-map.jsonl")
	pfWrite(t, p.pm, []byte(pbuf.String()))

	pilotSHA, err := longmemeval.ListSHA256(origs)
	if err != nil {
		t.Fatal(err)
	}
	plan := longmemeval.SamplePlan{Schema: "lme-sample-plan/1", PilotIDs: origs, DevIDs: []string{"dev_a", "dev_b", "dev_c"}, PilotSHA256: pilotSHA}
	p.plan = filepath.Join(p.private, "sample-plan.json")
	planBytes := pfJSON(t, p.plan, plan)
	bm.Sample = longmemeval.PlanBinding{PlanSHA256: sha(planBytes), PilotSHA256: pilotSHA}
	bmPath := filepath.Join(p.public, longmemeval.ManifestFile)
	pfJSON(t, bmPath, bm)

	// ---- price table, settings, freezes ----
	pt, err := os.ReadFile("../../e1/extract/testdata/price-table.json")
	if err != nil {
		t.Fatal(err)
	}
	ptPath := filepath.Join(root, "inputs", "price-table.json")
	pfWrite(t, ptPath, pt)
	openai := func(model string) string {
		return `{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"` + model + `","model_revision":"synthetic","token_limit_param":"max_completion_tokens",` +
			`"reasoning_effort":"high","max_output_tokens":16000,"schema_mode":"native","api_key_env":"` + pfKeyEnv + `"}`
	}
	fake := filepath.Join(root, "inputs", "fakeclaude")
	if err := os.MkdirAll(filepath.Dir(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho '2.1.319 (Claude Code)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for id, body := range map[string]string{
		"luna-ex": openai("gpt-6-luna"), "terra-ex": openai("gpt-6.1-terra"), "luna-ans": openai("gpt-6-luna"),
		"haiku": `{"provider":"claude-cli","binary_path":"` + fake + `","model":"claude-haiku-synthetic","model_revision":"synthetic","schema_mode":"native","timeout":"60s"}`,
	} {
		p.settings[id] = filepath.Join(root, "inputs", "settings-"+id+".json")
		pfWrite(t, p.settings[id], []byte(body))
	}
	emb, rr := filepath.Join(root, "inputs", "embed.json"), filepath.Join(root, "inputs", "rerank.json")
	for _, c := range [][2]string{{"../../../testdata/embedding/bge-m3-omlx.example.json", emb}, {"../../../testdata/rerank/bge-reranker-omlx.example.json", rr}} {
		b, err := os.ReadFile(c[0])
		if err != nil {
			t.Fatal(err)
		}
		pfWrite(t, c[1], b)
	}
	// the ledger: one settled spend of 1.25 USD
	if err := os.MkdirAll(filepath.Dir(p.ledger), 0o755); err != nil {
		t.Fatal(err)
	}
	l := artifact.OpenLedger(p.ledger)
	if err := l.Reserve(artifact.Reservation{ReservationID: "r1", Stage: "costonly", Provider: "openai", Model: "gpt-6-luna", RunID: "x", AttemptID: "a", Amount: artifact.MustMoney("1.5")}, artifact.MustMoney("100")); err != nil {
		t.Fatal(err)
	}
	if err := l.Settle("r1", artifact.MustMoney("1.25")); err != nil {
		t.Fatal(err)
	}
	ref := func(rel string) extract.FileRef {
		a, _ := filepath.Abs(filepath.Join("../../e1/extract/testdata", rel))
		b, err := os.ReadFile(a)
		if err != nil {
			t.Fatal(err)
		}
		return extract.FileRef{Path: a, SHA256: sha(b)}
	}
	for _, lane := range []struct{ id, key string }{{"luna-ex", "openai/gpt-6-luna"}, {"terra-ex", "openai/gpt-6.1-terra"}} {
		p.freezes[lane.id] = map[string]string{}
		sb, _ := os.ReadFile(p.settings[lane.id])
		for _, arm := range []string{"A", "B"} {
			f := extract.Freeze{Schema: extract.FreezeSchema, Stage: "extract:" + lane.id, PriceKey: lane.key, BackendProfileID: lane.id,
				RunnerSettings: extract.FileRef{Path: p.settings[lane.id], SHA256: sha(sb)},
				Prompts:        extract.Prompts{Common: ref("frozen/common.txt"), ArmA: ref("frozen/prompt-A.txt"), ArmB: ref("frozen/prompt-B.txt")},
				ResponseSchema: ref("frozen/schema.json"), InputFormat: ref("frozen/input-format.md"),
				PriceTable:    extract.FileRef{Path: ptPath, SHA256: sha(pt)},
				AttemptPolicy: extract.AttemptPolicy{MaxAttemptsPerTask: 3}, Limits: extract.CallLimits{TimeoutMS: 300000, MaxOutputTokens: 16000},
				// relative to the freeze directory: it must resolve to the very same ledger file
				Budget: extract.Budget{LedgerPath: "../" + filepath.ToSlash(pilot.LedgerPath), CeilingUSD: "100"}}
			fp := filepath.Join(root, "freezes", lane.id+"-"+arm+".json")
			pfJSON(t, fp, f)
			p.freezes[lane.id][arm] = fp
		}
	}
	p.inputsDoc = ManifestInputs{BenchmarkManifest: bmPath, SamplePlan: p.plan, PrivateMap: p.pm, PriceTable: ptPath, Ledger: p.ledger,
		Profiles: []ProfileInput{
			{ID: "luna-ex", Role: pilot.RoleExtractor, Backend: pilot.BackendAPI, Model: pilot.ModelLuna, Effort: "high", SettingsPath: p.settings["luna-ex"], PriceKey: "openai/gpt-6-luna"},
			{ID: "terra-ex", Role: pilot.RoleExtractor, Backend: pilot.BackendAPI, Model: pilot.ModelTerra, Effort: "high", SettingsPath: p.settings["terra-ex"], PriceKey: "openai/gpt-6.1-terra"},
			{ID: "luna-ans", Role: pilot.RoleAnswerer, Backend: pilot.BackendAPI, Model: pilot.ModelLuna, Effort: "high", SettingsPath: p.settings["luna-ans"], PriceKey: "openai/gpt-6-luna"},
			{ID: "haiku", Role: pilot.RoleJudge, Backend: pilot.BackendCLI, Model: "claude-haiku-synthetic", SettingsPath: p.settings["haiku"]}},
		Freezes: p.freezes, EmbeddingSettings: emb, RerankerSettings: rr, ModelSlots: 8}
	p.inputs = filepath.Join(root, "inputs", "manifest-inputs.json")
	p.writeInputs(t)
	p.mfile = filepath.Join(root, "manifest.json")
	p.cfg = filepath.Join(root, "run-config.json")
	pfJSON(t, p.cfg, RunConfig{Manifest: p.mfile, PublicRoot: p.public, PrivateMap: p.pm, RunRoot: p.runRoot, Ledger: p.ledger,
		ProfileSettings: p.settings, EmbeddingSettings: emb, RerankerSettings: rr, AllowHosted: true})
	return p
}

func (p *preflight) writeInputs(t *testing.T) { t.Helper(); pfJSON(t, p.inputs, p.inputsDoc) }

// build runs the real writer and stores the manifest where the run config expects it.
func (p *preflight) build(t *testing.T) pilot.Manifest {
	t.Helper()
	m, err := BuildManifest(p.inputs)
	if err != nil {
		t.Fatalf("manifest writer: %v", err)
	}
	b, err := MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	pfWrite(t, p.mfile, b)
	return m
}

func TestPreflightWriterAndLoaderAdmitSyntheticInputsWithoutAnyModelCall(t *testing.T) {
	p := newPreflight(t)
	m := p.build(t)
	if m.Answer.EmbeddingID == "bge-m3-mlx-fp16" || m.Answer.RerankerID == "BAAI-bge-reranker-v2-m3-mlx-fp16" {
		t.Fatalf("the manifest must carry the real search profile ids, not bare model names: %q %q", m.Answer.EmbeddingID, m.Answer.RerankerID)
	}
	if m.PrivateMap.SHA256 == "" || m.Budget.SpentBefore != 1_250_000_000 {
		t.Fatalf("private map pin or recorded spend missing: %+v", m.Budget)
	}
	e, err := LoadEnv(p.cfg, false, false)
	if err != nil {
		t.Fatalf("LoadEnv: %v", err)
	}
	if len(e.Cases) != pilot.PilotCases || len(e.Backends) != 4 {
		t.Fatalf("cases %d backends %d", len(e.Cases), len(e.Backends))
	}
	if err := e.validateRun(); err != nil {
		t.Fatalf("admission: %v", err)
	}
	// the event locator comes from public sources: turn 0 and 2 have events, the empty turn 1 none
	ci := e.CaseIn[e.Cases[0]]
	if len(ci.Events) != 2 || ci.Events[longmemeval.EventID(ci.Sources.NamespaceID, ci.Sources.Sessions[0].ID, 2)] != (EventLoc{0, 2}) {
		t.Fatalf("public locator: %+v", ci.Events)
	}
	// the run root binds to this manifest and serializes launchers
	unlock, err := e.bindRunRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.bindRunRoot(); err == nil {
		t.Fatal("a second concurrent launcher was admitted")
	}
	unlock()
	if unlock2, err := e.bindRunRoot(); err != nil {
		t.Fatalf("relaunch with the same manifest: %v", err)
	} else {
		unlock2()
	}
	e.ManifestSHA = "another-manifest"
	if _, err := e.bindRunRoot(); err == nil || !strings.Contains(err.Error(), "bound to another manifest") {
		t.Fatalf("a revised manifest must not reuse the run root: %v", err)
	}
	// a legitimately appended ledger (resume) still passes admission
	e.ManifestSHA = "x"
	if err := e.Ledger.Reserve(artifact.Reservation{ReservationID: "r2", Stage: "answer", Provider: "openai", Model: "gpt-6-luna", RunID: "y", AttemptID: "b", Amount: artifact.MustMoney("0.1")}, artifact.MustMoney("100")); err != nil {
		t.Fatal(err)
	}
	if err := e.validateRun(); err != nil {
		t.Fatalf("appended ledger must be admitted: %v", err)
	}
}

func TestPreflightRefusesTamperedInputs(t *testing.T) {
	type tamper struct {
		name, want string
		mutate     func(t *testing.T, p *preflight)
	}
	edit := func(path, old, new string) func(*testing.T, *preflight) {
		return func(t *testing.T, p *preflight) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), old) {
				t.Fatalf("fixture lacks %q", old)
			}
			pfWrite(t, path, []byte(strings.Replace(string(b), old, new, 1)))
		}
	}
	for _, tc := range []tamper{
		{"question text", "questions.jsonl differs", func(t *testing.T, p *preflight) { edit(p.questions, "dog's name", "cat's name")(t, p) }},
		{"private map", "private map differs", func(t *testing.T, p *preflight) { edit(p.pm, `"Rex"`, `"Max"`)(t, p) }},
		{"sample plan", "sample plan differs", func(t *testing.T, p *preflight) { edit(p.plan, "dev_a", "dev_z")(t, p) }},
		{"sources", "sources.json differs", func(t *testing.T, p *preflight) {
			edit(filepath.Join(p.public, "cases", "case_pilot_00", "sources.json"), "my dog is Rex", "my dog is Max")(t, p)
		}},
		{"export", "export differs", func(t *testing.T, p *preflight) {
			pfWrite(t, filepath.Join(p.public, "cases", "case_pilot_00", "export", artifact.ManifestName), []byte(`{"other":"export"}`))
		}},
		{"profile settings", "settings differ", func(t *testing.T, p *preflight) { edit(p.settings["luna-ans"], `"synthetic"`, `"changed"`)(t, p) }},
		{"embedding settings", "embedding settings differ", func(t *testing.T, p *preflight) {
			edit(p.inputsDoc.EmbeddingSettings, "bge-m3-mlx-fp16", "bge-m3-other")(t, p)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPreflight(t)
			p.build(t)
			tc.mutate(t, p)
			if _, err := LoadEnv(p.cfg, false, false); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestPreflightManifestWriterRefusesInconsistentDeclarations(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, p *preflight){
		"declared model differs from the settings": func(t *testing.T, p *preflight) {
			p.inputsDoc.Profiles[0].Model = pilot.ModelTerra
			p.inputsDoc.Profiles[0].PriceKey = "openai/gpt-6.1-terra"
		},
		"declared effort differs from the settings": func(t *testing.T, p *preflight) { p.inputsDoc.Profiles[2].Effort = "low" },
		"price key differs from the route":          func(t *testing.T, p *preflight) { p.inputsDoc.Profiles[0].PriceKey = "openai/gpt-6.1-terra" },
		"freeze accounts against another ledger": func(t *testing.T, p *preflight) {
			fp := p.freezes["luna-ex"]["A"]
			b, _ := os.ReadFile(fp)
			var f extract.Freeze
			if err := json.Unmarshal(b, &f); err != nil {
				t.Fatal(err)
			}
			f.Budget.LedgerPath = filepath.Join(t.TempDir(), "ledger.jsonl")
			pfJSON(t, fp, f)
		},
		"freeze for another tariff": func(t *testing.T, p *preflight) {
			fp := p.freezes["terra-ex"]["B"]
			b, _ := os.ReadFile(fp)
			var f extract.Freeze
			if err := json.Unmarshal(b, &f); err != nil {
				t.Fatal(err)
			}
			f.PriceKey = "openai/gpt-6-luna"
			pfJSON(t, fp, f)
		},
		"freeze replicates beyond r0": func(t *testing.T, p *preflight) {
			fp := p.freezes["luna-ex"]["B"]
			b, _ := os.ReadFile(fp)
			var f extract.Freeze
			if err := json.Unmarshal(b, &f); err != nil {
				t.Fatal(err)
			}
			f.Replication = []extract.Replication{{SegmentID: "s1", ReplicateIDs: []string{"r0", "r1"}}}
			pfJSON(t, fp, f)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPreflight(t)
			mutate(t, p)
			p.writeInputs(t)
			_, err := BuildManifest(p.inputs)
			if err == nil {
				t.Fatal("the writer accepted inconsistent inputs")
			}
			t.Log(err)
		})
	}
}

func TestPreflightAdmissionRefusesSubstitutedLedgerAndFreezes(t *testing.T) {
	p := newPreflight(t)
	p.build(t)
	e, err := LoadEnv(p.cfg, false, false)
	if err != nil {
		t.Fatal(err)
	}
	// every cell's freeze is checked before the first call: break the LAST lane's freeze
	last := e.cells()[len(e.cells())-1]
	fp := e.FreezePath[last]
	orig, _ := os.ReadFile(fp)
	if err := e.validateRun(); err != nil {
		t.Fatal(err)
	}
	var f extract.Freeze
	if err := json.Unmarshal(orig, &f); err != nil {
		t.Fatal(err)
	}
	f.Budget.CeilingUSD = "50"
	pfJSON(t, fp, f)
	if err := e.validateRun(); err == nil {
		t.Fatal("a changed freeze was admitted")
	}
	pfWrite(t, fp, orig)
	// ledger replaced by a fresh file: must be refused before any dispatch
	pfWrite(t, p.ledger, nil)
	if err := e.validateRun(); err == nil || !strings.Contains(err.Error(), "historical") {
		t.Fatalf("fresh ledger: %v", err)
	}
}
