package evaluation

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed"
	embedconfig "github.com/YegorMy/minerva/embed/config"
	embedfake "github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/extract"
	"github.com/YegorMy/minerva/experiments/e1/harness"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	rerankconfig "github.com/YegorMy/minerva/rerank/config"
	rerankfake "github.com/YegorMy/minerva/rerank/fake"
	"github.com/YegorMy/minerva/runner"
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, e := artifact.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func pin(t *testing.T, path string, b []byte) FilePin {
	t.Helper()
	if e := os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
	return FilePin{Path: path, SHA256: artifact.SHA256Hex(b)}
}
func fixture(t *testing.T) (string, PrepareOptions) {
	t.Helper()
	root := t.TempDir()
	exdir := filepath.Join(root, "export")
	text := "Synthetic amber is ready."
	sha := artifact.SHA256Hex([]byte(text))
	wire, _ := artifact.MarshalWire(artifact.WireConversation{ConversationID: "c", ContextID: "c", Events: []artifact.WireEvent{{EventID: "e", Role: "user", Text: text}}})
	_, err := artifact.WriteExport(exdir, artifact.ExportBuild{Suite: artifact.SuiteSynth, SnapshotID: "initial", InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: extract.FrozenInputFormatSHA256}, Contexts: []artifact.ContextBuild{{ContextID: "c", FamilyID: "f", Segments: []artifact.SegmentBuild{{SegmentID: "c", WireInput: wire, Canonical: map[string][]byte{sha: []byte(text)}, Aliases: []artifact.Alias{{Alias: "e", EventID: "e", Revision: 1, SliceEnd: len(text), CanonicalTextSHA256: sha}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	ex, err := artifact.ReadExport(exdir)
	if err != nil {
		t.Fatal(err)
	}
	settings := []byte(`{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"gpt-6-luna","model_revision":"synthetic","max_output_tokens":16000,"token_limit_param":"max_completion_tokens","reasoning_effort":"high","schema_mode":"prompt","api_key_env":"SYNTHETIC_UNUSED_KEY"}`)
	sp := pin(t, filepath.Join(root, "runner.json"), settings)
	extractSettings := []byte(strings.Replace(string(settings), `"model":"gpt-6-luna"`, `"model":"gpt-6.1-terra"`, 1))
	ep := pin(t, filepath.Join(root, "runner-terra.json"), extractSettings)
	extractProfile, err := RunnerProfile(extractSettings)
	if err != nil {
		t.Fatal(err)
	}

	profile, err := RunnerProfile(settings)
	if err != nil {
		t.Fatal(err)
	}
	ref := func(name string) extract.FileRef {
		p, e := filepath.Abs(filepath.Join("..", "extract", "testdata", name))
		if e != nil {
			t.Fatal(e)
		}
		b, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		return extract.FileRef{Path: p, SHA256: artifact.SHA256Hex(b)}
	}
	price := ref("price-table.json")
	freeze := extract.Freeze{FinancialProtocol: artifact.FinancialProtocol, Schema: extract.FreezeSchema, Stage: "test", PriceKey: "openai/gpt-6.1-terra", BackendProfileID: "synthetic", RunnerSettings: extract.FileRef{Path: ep.Path, SHA256: ep.SHA256}, Prompts: extract.Prompts{Common: ref("frozen/common.txt"), ArmA: ref("frozen/prompt-A.txt"), ArmB: ref("frozen/prompt-B.txt")}, ResponseSchema: ref("frozen/schema.json"), InputFormat: ref("frozen/input-format.md"), AttemptPolicy: extract.AttemptPolicy{MaxAttemptsPerTask: 1}, Limits: extract.CallLimits{TimeoutMS: 1000, MaxOutputTokens: 16000}, Replication: []extract.Replication{}, PriceTable: price, Budget: extract.Budget{CeilingUSD: "100"}}
	fp := pin(t, filepath.Join(root, "extract.json"), mustJSON(t, freeze))
	eb, err := os.ReadFile("../../../testdata/embedding/bge-m3-omlx.example.json")
	if err != nil {
		t.Fatal(err)
	}
	es, _ := embedconfig.Parse(eb)
	em, err := embedconfig.New(es, embedconfig.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rb, err := os.ReadFile("../../../testdata/rerank/bge-reranker-omlx.example.json")
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := rerankconfig.Parse(rb)
	rr, err := rerankconfig.New(rs, rerankconfig.Options{})
	if err != nil {
		t.Fatal(err)
	}
	search := model.SearchProfile{EmbeddingProfileID: em.Profile().ID, RerankerProfileID: rr.Profile().ID, CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, MaxPairs: 50}
	search.ID = model.SearchProfileID(search)
	i, s := harness.AnswerProtocol()
	m := Manifest{FinancialProtocol: artifact.FinancialProtocol, Schema: ManifestSchema, Execution: ExecutionPin{SourceCommit: strings.Repeat("a", 40), BinarySHA256: strings.Repeat("b", 64)}, OriginalSnapshot: "initial", Snapshots: []SnapshotPin{{ID: "initial", Dir: exdir, ManifestSHA256: ex.ManifestSHA256}}, Cases: pin(t, filepath.Join(root, "cases.json"), mustJSON(t, CasesFile{CasesSchema, []Case{{ID: "q", FamilyID: "f", SnapshotID: "initial", ContextIDs: []string{"c"}, Question: "What is ready?"}}})), GoldSHA256: strings.Repeat("c", 64), Rubric: pin(t, filepath.Join(root, "rubric.txt"), []byte("Judge semantic support and abstention independently.")), BlindSeed: strings.Repeat("d", 64), BlindCitationPolicy: "current-part-context-no-sufficiency/1", Schedule: []harness.CaseKey{{CaseID: "q", Arm: "A", ReplicateID: "r0"}, {CaseID: "q", Arm: "B", ReplicateID: "r0"}, {CaseID: "q", Arm: "C", ReplicateID: "r0"}}, ExtractionFreeze: fp, ExtractionProfile: extractProfile, EmbeddingSettings: pin(t, filepath.Join(root, "embed.json"), eb), EmbeddingProfile: em.Profile(), RerankerSettings: pin(t, filepath.Join(root, "rerank.json"), rb), RerankerProfile: rr.Profile(), SearchProfile: search, Projection: retrieval.DefaultProjection(), DensePolicy: "cosine-fullscan-id-tie/1", EmbeddingBatchSize: 32, IndexTimeoutMS: 300000, RetrievalTimeoutMS: 300000, PackingVersion: harness.PayloadVersion, MemoryBytes: 8192, AnswerSettings: sp, AnswerProfile: profile, AnswerInstructionsSHA256: artifact.SHA256Hex([]byte(i)), AnswerSchemaSHA256: artifact.SHA256Hex(s), AnswerMaxAttempts: 3, AnswerTimeoutMS: 300000, AnswerConcurrency: 2, AnswerBackoffMS: []int{10000, 30000, 90000}, ProtocolErrorPolicy: "retry-within-max3-first-valid-count-all/1", PriceTable: FilePin{Path: price.Path, SHA256: price.SHA256}, PriceKey: "openai/gpt-6-luna", CeilingUSD: "100"}
	path := filepath.Join(root, "manifest.json")
	pin(t, path, mustJSON(t, m))
	return path, PrepareOptions{RunDir: filepath.Join(root, "eval"), ExtractA: filepath.Join(root, "A"), ExtractB: filepath.Join(root, "B")}
}

type fixtureBackend struct{ p runner.Profile }

func (b fixtureBackend) Profile() runner.Profile { return b.p }
func (b fixtureBackend) Generate(context.Context, runner.Request) runner.Completion {
	one, z := int64(1), int64(0)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"records":[{"text":"Amber is ready.","basis":"reported","record_kind":"fact","subject":"amber","attribution":"user","scope":"","valid_from":null,"valid_to":null,"sources":[{"event_id":"e","quote":"amber is ready"}]}]}`), Usage: runner.Usage{ProviderRequests: &one, InputTokens: &one, OutputTokens: &one, CacheReadTokens: &z, CacheWriteTokens: &z}}
}

type countEmbed struct {
	embed.Embedder
	n int
}

func (e *countEmbed) Embed(ctx context.Context, kind string, ss []string) ([][]float32, model.Usage, error) {
	e.n++
	return e.Embedder.Embed(ctx, kind, ss)
}

func readyFixture(t *testing.T) (*Loaded, PrepareOptions, *countEmbed) {
	t.Helper()
	path, o := fixture(t)
	l, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for arm, dir := range map[string]string{"A": o.ExtractA, "B": o.ExtractB} {
		if _, err = extract.Run(context.Background(), extract.Options{ExportDir: l.Exports["initial"].Dir, RunDir: dir, FreezePath: l.Manifest.ExtractionFreeze.Path, Arm: arm, Backend: fixtureBackend{l.Manifest.ExtractionProfile}, Concurrency: 1}); err != nil {
			t.Fatal(err)
		}
	}
	e := &countEmbed{Embedder: embedfake.New()}
	r := rerankfake.New()
	l.Embedder = e
	l.Reranker = r
	l.Manifest.EmbeddingProfile = e.Profile()
	l.Manifest.RerankerProfile = r.Profile()
	l.Manifest.SearchProfile.EmbeddingProfileID = e.Profile().ID
	l.Manifest.SearchProfile.RerankerProfileID = r.Profile().ID
	l.Manifest.SearchProfile.ID = model.SearchProfileID(l.Manifest.SearchProfile)
	return l, o, e
}
func TestLoadOfflinePinsScopeAndProtocol(t *testing.T) {
	path, _ := fixture(t)
	l, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Manifest.Schedule) != 3 {
		t.Fatal("schedule")
	}
	if err = os.WriteFile(l.Manifest.Cases.Path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(path); err == nil {
		t.Fatal("changed cases accepted")
	}
}
func TestPrepareDurableResumeAndBoundPlan(t *testing.T) {
	l, o, e := readyFixture(t)
	p, err := Prepare(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != 3 {
		t.Fatal("lost denominator")
	}
	for _, r := range p.Rows {
		if r.Status != "ready" {
			t.Fatalf("%+v", r)
		}
	}
	calls := e.n
	if _, err = Prepare(context.Background(), l, o); err != nil || e.n != calls {
		t.Fatalf("resume called embedder: %v", err)
	}
	if _, err = ReadPlan(l, o.RunDir, receipt(t, o.RunDir)); err != nil {
		t.Fatal(err)
	}
	p.Rows[0].Retrieval.Packed.Payload = []byte(`{"memory":[]}`)
	p.Rows[0].Retrieval.Packed.SHA256 = artifact.SHA256Hex(p.Rows[0].Retrieval.Packed.Payload)
	if err = os.WriteFile(filepath.Join(o.RunDir, "RETRIEVAL-PLAN.json"), mustJSON(t, p), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = ReadPlan(l, o.RunDir, receipt(t, o.RunDir)); err == nil {
		t.Fatal("changed retrieval payload accepted")
	}
}
func TestInterruptedRetrievalRemainsError(t *testing.T) {
	l, o, e := readyFixture(t)
	p, err := Prepare(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	calls := e.n
	key, _ := artifact.HashArray("e1-case-key/1", p.Rows[0].Key)
	if err = os.Remove(filepath.Join(o.RunDir, "rows", key, "RESULT.json")); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(o.RunDir, "RETRIEVAL-RECEIPT.json"))
	if err = os.Remove(filepath.Join(o.RunDir, "RETRIEVAL-PLAN.json")); err != nil {
		t.Fatal(err)
	}
	p, err = Prepare(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	if p.Rows[0].ErrorClass != "retrieval_interrupted" || e.n != calls {
		t.Fatal("interrupted retrieval retried or hidden")
	}
}
