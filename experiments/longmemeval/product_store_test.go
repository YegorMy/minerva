package longmemeval

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/minervaexport"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/runner"
)

var productAuth = model.Auth{Principal: "local-owner", Owner: true, Writable: true}

func TestProductStoreImportP2ResumeAndIndex(t *testing.T) {
	ctx := context.Background()
	items := fixtureItems(t)[:2]
	// An omitted turn must not renumber the following source/event references.
	items[0].HaystackSessions[0] = append([]RawTurn{{Role: "user"}}, items[0].HaystackSessions[0]...)
	var dirs []string
	var sources []SourceNamespace
	var scopes [][]string
	for _, it := range items {
		root := t.TempDir()
		out, err := BuildCase(ctx, testSecret, it, filepath.Join(root, "case"), 16000, true)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(root, "case", "sources.json"))
		if err != nil {
			t.Fatal(err)
		}
		var src SourceNamespace
		if err = json.Unmarshal(b, &src); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "product")
		if err = ImportProductStore(ctx, src, dir); err != nil {
			t.Fatal(err)
		}
		rd, err := minervaexport.OpenReader(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range src.Sessions {
			parts, _, err := rd.ReadContext(ctx, ContextID(src.NamespaceID, s.ID))
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, turn := range s.Turns {
				if turn.Content == "" {
					continue
				}
				if n >= len(parts) {
					t.Fatal("source turn lost")
				}
				p := parts[n]
				n++
				if p.EventID != EventID(src.NamespaceID, s.ID, turn.Ordinal) || p.Role != turn.Role || string(p.Text) != turn.Content || p.Time == nil || *p.Time != s.Time.Normal {
					t.Fatalf("source identity/role/bytes/date changed: %+v", p)
				}
			}
			if n != len(parts) {
				t.Fatal("unexpected source parts")
			}
		}
		if err = rd.Close(); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
		sources = append(sources, src)
		scopes = append(scopes, out.Question.ContextIDs)
	}
	rd, err := minervaexport.OpenReader(ctx, dirs[1])
	if err != nil {
		t.Fatal(err)
	}
	parts, _, _ := rd.ReadContext(ctx, scopes[0][0])
	rd.Close()
	if len(parts) != 0 {
		t.Fatal("another case's sources leaked into the store")
	}

	gen := &productGenerator{t: t}
	driveProduct(t, dirs[0], sources[0].NamespaceID, scopes[0], gen)
	svc, err := minerva.Open(ctx, dirs[0], minerva.WithEmbedder(fake.New()))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	evidence, err := svc.BuildEvidenceIndex(ctx, productAuth, model.BuildRequest{SpaceID: sources[0].NamespaceID, Kind: model.GenerationVector})
	if err != nil {
		t.Fatal(err)
	}
	beliefs, err := svc.BuildBeliefIndex(ctx, productAuth, model.BuildRequest{SpaceID: sources[0].NamespaceID, Kind: model.GenerationBeliefVector})
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Documents == nil || *evidence.Documents == 0 || beliefs.Documents == nil || *beliefs.Documents != int64(len(scopes[0])) {
		t.Fatalf("indexes: evidence=%+v beliefs=%+v", evidence, beliefs)
	}
}

func TestProductStoreNeverOverwritesExistingDirectory(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep")
	if err := os.WriteFile(keep, []byte("owner data"), 0600); err != nil {
		t.Fatal(err)
	}
	src := SourceNamespace{Schema: SourcesSchema, NamespaceID: "ns", Sessions: []SourceSession{{ID: "session", Time: SessionTime{Normal: "2023-05-20T02:21:00Z"}, Turns: []SourceTurn{{Role: "user", Content: "source"}}}}}
	if err := ImportProductStore(context.Background(), src, dir); !os.IsExist(err) {
		t.Fatalf("want existing destination error: %v", err)
	}
	b, err := os.ReadFile(keep)
	if err != nil || string(b) != "owner data" {
		t.Fatalf("owner data changed: %v", err)
	}
}

// Fake Luna uses the existing P2 interfaces, not a second extraction pipeline.
type productGenerator struct {
	t     *testing.T
	calls int
}

func (*productGenerator) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "gpt-6-luna", ReasoningEffort: "high", ModelRevision: "test", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "test/1"}
}
func (g *productGenerator) Run(_ context.Context, r runner.Request) (runner.Result, error) {
	g.calls++
	var wire model.WireConversation
	if err := json.Unmarshal([]byte(r.Input), &wire); err != nil || len(wire.Events) == 0 {
		g.t.Fatalf("invalid P2 input: %v", err)
	}
	ev := wire.Events[0]
	item := extraction.ExtractionItem{LocalID: "i1", Statement: ev.Text, Basis: "reported", RecordKind: model.RecordFact, Actor: "user", Scope: extraction.ItemScope{Kind: "unknown"}, OccurredAt: extraction.ItemTime{Kind: extraction.TimeUnknown}, ValidFrom: extraction.ItemTime{Kind: extraction.TimeUnknown}, Evidence: []extraction.ItemEvidence{{Alias: ev.EventID, Quote: ev.Text}}}
	payload, err := json.Marshal(extraction.ExtractionOutput{SchemaVersion: extraction.OutputSchemaVersion, Items: []extraction.ExtractionItem{item}})
	return runner.Result{TaskID: r.TaskID, AttemptID: r.AttemptID, Status: runner.StatusOK, Payload: payload, Usage: runner.Usage{AdapterAttempts: 1}}, err
}

type productPrice struct{}

func (productPrice) PriceTableID() string                                  { return "" }
func (productPrice) Reserve(runner.Profile, runner.Request) (int64, error) { return 0, nil }
func (productPrice) Cost(runner.Profile, runner.Usage) (int64, bool)       { return 0, false }

func driveProduct(t *testing.T, dir, space string, scope []string, gen *productGenerator) {
	t.Helper()
	ctx := context.Background()
	open := func() *sqlite.Store {
		b, err := blobfs.New(filepath.Join(dir, "blobs"))
		if err != nil {
			t.Fatal(err)
		}
		st, err := sqlite.Open(ctx, dir, b)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	tmpl := morpheus.RequestTemplate{Instructions: FramingText + "\nExtract the reported facts.", Schema: extraction.OutputSchema()}
	schema, err := runner.CompileSchema(tmpl.Schema)
	if err != nil {
		t.Fatal(err)
	}
	profile := gen.Profile()
	cfg := model.ExtractionConfig{Version: model.ConfigVersion, PromptSHA256: artifact.SHA256Hex([]byte(tmpl.Instructions)), SchemaSHA256: artifact.SHA256Hex(schema.Canonical()), OutputSchemaVer: extraction.OutputSchemaVersion, RunnerProfile: profile, RunnerProfileID: model.RunnerProfileDigest(profile), SegmentationSpec: segment.SpecSHA256(), SegmentBytes: 16000, WireFormat: model.WireFormatVersion, VisibleParts: model.VisiblePartsVersion, MappingVersion: model.MappingVersion, ResolverVersion: model.ResolverVersion, ApplyPolicy: model.ApplyPolicyVersion, TimePolicy: model.TimePolicyVersion, SourceNamespace: space}
	job, err := st.CreateJob(ctx, productAuth, model.JobSpec{SpaceID: space, Principal: productAuth.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: scope, LedgerID: "synthetic-lme", Budget: model.BudgetLimits{Mode: model.BudgetSubscription, MaxCalls: model.Cap(10), MaxCallsPerWork: 1}})
	if err != nil {
		t.Fatal(err)
	}
	driver := func(st *sqlite.Store) *morpheus.Driver {
		ex, err := morpheus.New(productAuth, st, gen, productPrice{}, nil, morpheus.Config{Owner: "test", Template: &tmpl, Apply: st})
		if err != nil {
			t.Fatal(err)
		}
		d, err := morpheus.NewDriver(ex, st, morpheus.DriverConfig{Auth: productAuth, Space: space, JobID: job.ID})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	sum, err := driver(st).Run(ctx)
	if err != nil || sum.Applied != len(scope) || gen.calls != len(scope) {
		t.Fatalf("P2: %+v calls=%d err=%v", sum, gen.calls, err)
	}
	before, err := st.LedgerTotals(ctx, productAuth, job.LedgerID)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	st = open()
	defer st.Close()
	sum, err = driver(st).Resume(ctx)
	if err != nil || gen.calls != len(scope) {
		t.Fatalf("resume: %+v calls=%d err=%v", sum, gen.calls, err)
	}
	after, err := st.LedgerTotals(ctx, productAuth, job.LedgerID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("resume charged again: before=%+v after=%+v err=%v", before, after, err)
	}
}
