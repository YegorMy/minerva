package eval

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
)

func TestSharedRetrievalPinsCompleteChunkSetAndKeepsFakeUnscored(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	baseline := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB1, CodeRevision: "test"})
	if baseline.Failed() {
		t.Fatal(baseline.Markdown(), baseline.Cases)
	}
	if len(baseline.Indexes) != 1 || baseline.Indexes[0].Manifest.Chunks != 48 || len(baseline.Indexes[0].Generations) != 1 || baseline.Indexes[0].BuildMS <= 0 {
		t.Fatalf("bad shared index: %+v", baseline.Indexes)
	}
	paired := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3Contract, CodeRevision: "test", ExpectedManifests: baseline.Manifest.ChunkManifests})
	if paired.Failed() {
		t.Fatal(paired.Markdown(), paired.Cases)
	}
	for _, report := range []Report{baseline, paired} {
		if report.Manifest.Strategy != model.StrategyHybridRRFV1 {
			t.Fatal("evaluation default changed with vector availability")
		}
		for _, c := range report.Cases {
			if c.Evidence == nil || c.Evidence.Coverage.Strategy != report.Manifest.Strategy || c.Evidence.Coverage.Routes[1].Status == model.RouteStatusDisabled {
				t.Fatal("evaluation did not pin concrete hybrid", c)
			}
		}
	}
	if len(paired.Indexes) != 1 || len(paired.Indexes[0].Generations) != 2 || paired.Indexes[0].Manifest.SHA256 != baseline.Indexes[0].Manifest.SHA256 {
		t.Fatal("unpaired source chunks")
	}
	for _, r := range paired.Cases {
		if r.Metrics.Hit != nil || r.Metrics.CompleteSupport != nil || r.Metrics.CorrectAbsence != nil || r.Metrics.PartialSupport != nil {
			t.Fatalf("fake scored as semantic: %+v", r)
		}
		if r.ProviderUsage == nil || r.ProviderUsage.Calls == nil || *r.ProviderUsage.Calls != 1 {
			t.Fatalf("query was repeated or unmeasured: %+v", r)
		}
		if r.AbsentSupport && r.EmptyResponse == nil {
			t.Fatal("absence probe not recorded")
		}
	}
}

type failingQueryEmbedder struct{ embed.Embedder }

func (e failingQueryEmbedder) Profile() model.EmbeddingProfile {
	p := e.Embedder.Profile()
	p.Provider = "synthetic-query-failure-test"
	p.ID = model.EmbeddingProfileID(p)
	return p
}

func (e failingQueryEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	if kind == embed.KindQuery {
		calls := int64(1)
		return nil, model.Usage{Calls: &calls}, errors.New("PRIVATE_PROVIDER_INPUT")
	}
	return e.Embedder.Embed(ctx, kind, texts)
}

func TestDenseRetrievalIsExplicitUnscoredWithFakeAndIncompleteOnFailure(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	s.Cases = s.Cases[:2]
	for _, opts := range []RetrievalOptions{
		{Profile: ProfileB1, Strategy: model.StrategyDenseOnlyV1},
		{Profile: ProfileB3Contract, Strategy: "unknown"},
		{Profile: ProfileB1, Strategy: model.StrategyAutoV1},
		{Profile: ProfileB3Contract, Strategy: model.StrategyAutoV1},
		{Profile: ProfileB3BGE, Strategy: model.StrategyAutoV1},
		{Profile: ProfileB3Voyage, Strategy: model.StrategyAutoV1},
	} {
		r := RunRetrieval(context.Background(), s, opts)
		if !r.Failed() || len(r.Indexes) != 0 {
			t.Fatal("invalid strategy built an index", r)
		}
		if opts.Strategy == model.StrategyAutoV1 && r.Cases[0].ErrorCode != "invalid_search_strategy" {
			t.Fatal("auto was not rejected before provider setup", r.Cases)
		}
	}
	r := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3Contract, Strategy: model.StrategyDenseOnlyV1})
	if r.Failed() || r.Manifest.Strategy != model.StrategyDenseOnlyV1 || len(r.Indexes[0].Generations) != 2 {
		t.Fatal("dense strategy lost pinned indexes", r.Markdown())
	}
	for _, c := range r.Cases {
		if c.Metrics.Hit != nil || c.Metrics.PartialSupport != nil || c.Metrics.CompleteSupport != nil || c.Metrics.CorrectAbsence != nil || c.Route != "evidence-dense-only-v1" {
			t.Fatal("fake dense scored or strategy mislabeled", c)
		}
	}
	r = RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3BGE, Strategy: model.StrategyDenseOnlyV1, Embedder: failingQueryEmbedder{fake.New()}, ExpectedManifests: r.Manifest.ChunkManifests})
	if !r.Failed() || len(r.Cases) != 2 {
		t.Fatal("query failure omitted", r)
	}
	for _, c := range r.Cases {
		if c.Outcome != "error" || c.ErrorCode != "selected_vector_incomplete" || c.Metrics.Hit != nil || c.Metrics.CorrectAbsence != nil || len(c.Evidence.Hits) != 0 {
			t.Fatal("failed vector scored or silently fell back", c)
		}
	}
}

func TestSharedRetrievalMismatchAndCancellationRemainFailures(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	r := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3Contract, ExpectedManifests: map[string]string{"bilingual": strings.Repeat("0", 64)}})
	if !r.Failed() || len(r.Cases) != 48 || len(r.Indexes) != 1 || r.Indexes[0].Usage.Calls == nil || *r.Indexes[0].Usage.Calls != 0 {
		t.Fatalf("manifest mismatch made embedding calls or disappeared: %+v", r)
	}
	for _, c := range r.Cases {
		if c.Outcome != "error" || c.Metrics.Hit != nil {
			t.Fatalf("failed setup became quality result: %+v", c)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r = RunRetrieval(ctx, s, RetrievalOptions{Profile: ProfileB1, Observe: func(Result) { cancel() }})
	if !r.Failed() || r.Cases[0].Outcome != "measured" {
		t.Fatal("first measured result missing", r.Cases)
	}
	for _, c := range r.Cases[1:] {
		if c.Outcome != "not_run" || c.ErrorCode != "cancelled" {
			t.Fatalf("cancelled query disappeared: %+v", c)
		}
	}
}

func TestSharedRetrievalRejectsContractSuiteAndUnpinnedRealProfile(t *testing.T) {
	r := RunRetrieval(context.Background(), loadedSuite(t), RetrievalOptions{Profile: ProfileB1})
	if !r.Failed() || r.Cases[0].ErrorCode != "retrieval_requires_search_cases" {
		t.Fatal(r.Cases)
	}
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	r = RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3BGE})
	if !r.Failed() || r.Cases[0].ErrorCode != "embedder_required" {
		t.Fatal(r.Cases)
	}
}

func TestUsageAggregationPreservesUnknownAndRejectsOverflow(t *testing.T) {
	u := knownZeroUsage()
	one := int64(1)
	addUsage(&u.Calls, &one)
	if u.Calls == nil || *u.Calls != 1 {
		t.Fatal(u)
	}
	addUsage(&u.InputTokens, nil)
	addUsage(&u.InputTokens, &one)
	if u.InputTokens != nil {
		t.Fatal("unknown usage became known")
	}
	max := int64(math.MaxInt64)
	u = model.Usage{Calls: &max}
	addUsage(&u.Calls, &one)
	if u.Calls != nil {
		t.Fatal("overflow reported a measurement")
	}
}
