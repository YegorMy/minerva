package eval

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
)

type validationEmbedder struct {
	embed.Embedder
	normalized bool
	defect     string
}

func (e validationEmbedder) Profile() model.EmbeddingProfile {
	p := e.Embedder.Profile()
	p.Provider = "synthetic-admission-test"
	p.Normalized = e.normalized
	p.ID = model.EmbeddingProfileID(p)
	return p
}
func (e validationEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	v, u, err := e.Embedder.Embed(ctx, kind, texts)
	if err != nil {
		return v, u, err
	}
	switch e.defect {
	case "embedding_unavailable_or_failed":
		return nil, u, errors.New("PRIVATE_PROVIDER_PAYLOAD")
	case "vector_count":
		return nil, u, nil
	}
	for i := range v {
		switch e.defect {
		case "vector_norm":
			scale := float32(1.00523)
			if i%2 == 1 {
				scale = 0.99793
			}
			for j := range v[i] {
				v[i][j] *= scale
			}
		case "vector_dimensions":
			v[i] = v[i][:1]
		case "vector_nonfinite":
			v[i][0] = float32(math.Inf(1))
		case "vector_zero_cosine":
			clear(v[i])
		}
	}
	return v, u, nil
}

func TestUnnormalizedCosineAndBoundedBuildReasons(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	s.Cases = s.Cases[:1]
	baseline := RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB1})
	if baseline.Failed() {
		t.Fatal(baseline.Markdown())
	}
	run := func(e validationEmbedder) Report {
		return RunRetrieval(context.Background(), s, RetrievalOptions{Profile: ProfileB3Qwen, Strategy: model.StrategyDenseOnlyV1, Embedder: e, ExpectedManifests: baseline.Manifest.ChunkManifests})
	}
	control := run(validationEmbedder{Embedder: fake.New(), normalized: true})
	loose := run(validationEmbedder{Embedder: fake.New(), normalized: false, defect: "vector_norm"})
	if control.Failed() || loose.Failed() || len(control.Cases[0].Evidence.Hits) == 0 || len(loose.Cases[0].Evidence.Hits) == 0 {
		t.Fatal("cosine admission failed", control.Cases, loose.Cases)
	}
	if !reflect.DeepEqual(control.Cases[0].Evidence.Hits[0], loose.Cases[0].Evidence.Hits[0]) {
		t.Fatal("cosine top hit changed under positive rescaling")
	}
	if control.Manifest.Embedding.ID == loose.Manifest.Embedding.ID || loose.Manifest.Embedding.Normalized {
		t.Fatal("normalization declaration not bound to profile")
	}
	for _, defect := range []string{"vector_count", "vector_dimensions", "vector_nonfinite", "vector_zero_cosine", "vector_norm", "embedding_unavailable_or_failed"} {
		for _, normalized := range []bool{false, true} {
			if defect == "vector_norm" && !normalized {
				continue
			}
			r := run(validationEmbedder{Embedder: fake.New(), normalized: normalized, defect: defect})
			if !r.Failed() || len(r.Indexes) != 1 || r.Indexes[0].ErrorCode != "retrieval_setup" || r.Indexes[0].ErrorReason != defect || r.Cases[0].ErrorCode != "retrieval_setup" || r.Cases[0].Metrics.Hit != nil {
				t.Fatalf("%s norm=%v: %+v %+v", defect, normalized, r.Indexes, r.Cases)
			}
			if r.Indexes[0].Usage.Calls == nil || *r.Indexes[0].Usage.Calls != 1 {
				t.Fatal("failed build cost lost")
			}
			b, _ := json.Marshal(r)
			if strings.Contains(string(b), "PRIVATE_PROVIDER_PAYLOAD") {
				t.Fatal("provider error leaked")
			}
		}
	}
}
