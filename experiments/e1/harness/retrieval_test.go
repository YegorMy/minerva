package harness

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed"
	embedfake "github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
	rerankfake "github.com/YegorMy/minerva/rerank/fake"
)

type captureEmbed struct {
	embed.Embedder
	inputs  []string
	kinds   []string
	corrupt bool
}

func (e *captureEmbed) Embed(ctx context.Context, k string, ss []string) ([][]float32, model.Usage, error) {
	e.inputs = append(e.inputs, ss...)
	e.kinds = append(e.kinds, k)
	v, u, err := e.Embedder.Embed(ctx, k, ss)
	if e.corrupt && len(v) > 0 {
		v[0][0] = float32(math.NaN())
	}
	return v, u, err
}

type captureRerank struct {
	rerank.Reranker
	inputs []string
	calls  int
	fail   bool
}

func (r *captureRerank) Rerank(ctx context.Context, q string, ss []string) ([]float64, model.RerankUsage, error) {
	r.calls++
	r.inputs = append(r.inputs, ss...)
	if r.fail {
		return nil, model.RerankUsage{}, errors.New("synthetic unavailable")
	}
	return r.Reranker.Rerank(ctx, q, ss)
}
func retrievalFixture(n int) ([]Unit, *captureEmbed, *captureRerank, model.SearchProfile) {
	units := make([]Unit, n)
	for i := range units {
		units[i] = Unit{ID: fmt.Sprintf("u%03d", n-i), Text: "common synthetic text", Sources: []model.SpanRef{{EventID: fmt.Sprintf("e%d", i), Revision: 1, End: 2}}}
	}
	e := &captureEmbed{Embedder: embedfake.New()}
	r := &captureRerank{Reranker: rerankfake.New()}
	p := model.SearchProfile{EmbeddingProfileID: e.Profile().ID, RerankerProfileID: r.Profile().ID, CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, MaxPairs: 50}
	p.ID = model.SearchProfileID(p)
	return units, e, r, p
}
func TestDenseWholeUnitsTop50AndNoMetadataEmbedding(t *testing.T) {
	u, e, r, p := retrievalFixture(57)
	u[0].Derived = &Metadata{Basis: "explicit", Subject: "PRIVATE METADATA", RecordKind: "fact"}
	idx, err := BuildDense(context.Background(), u, e, e.Profile())
	if err != nil {
		t.Fatal(err)
	}
	if len(e.kinds) != 2 || idx.EmbeddingInvocations != 2 {
		t.Fatal("wrong batching")
	}
	for _, text := range e.inputs {
		if strings.Contains(text, "PRIVATE") {
			t.Fatal("metadata embedded")
		}
	}
	result, err := Retrieve(context.Background(), idx, "common", e, r, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.DenseIDs) != 50 || result.DenseIDs[0] != "u001" || result.DenseIDs[49] != "u050" || r.calls != 1 || result.QueryInvocations != 1 {
		t.Fatalf("candidate policy %+v", result)
	}
	if len(result.Packed.IncludedIDs) <= 5 || len(result.Packed.Payload) > 8192 {
		t.Fatal("packing cutoff or budget")
	}
	if len(r.inputs) != 50 {
		t.Fatal("rerank pool differs")
	}
}
func TestDenseCacheBindingEmptyAndModelErrors(t *testing.T) {
	u, e, r, p := retrievalFixture(1)
	idx, err := BuildDense(context.Background(), u, e, e.Profile())
	if err != nil {
		t.Fatal(err)
	}
	u[0].Text = "changed"
	if ValidateDense(idx, u, e.Profile()) == nil {
		t.Fatal("stale cache accepted")
	}
	r.fail = true
	res, err := Retrieve(context.Background(), idx, "q", e, r, p)
	if err == nil || len(res.Packed.Payload) != 0 {
		t.Fatal("rerank error became memory")
	}
	e.corrupt = true
	if bad, err := BuildDense(context.Background(), u, e, e.Profile()); err == nil || bad.Schema != "" {
		t.Fatal("invalid vector accepted")
	}
	e.corrupt = false
	empty, err := BuildDense(context.Background(), nil, e, e.Profile())
	if err != nil {
		t.Fatal(err)
	}
	res, err = Retrieve(context.Background(), empty, "q", e, r, p)
	if err != nil || res.QueryInvocations != 0 || res.RerankInvocations != 0 || string(res.Packed.Payload) != "{\"memory\":[]}" {
		t.Fatal("empty corpus not explicit success")
	}
}
