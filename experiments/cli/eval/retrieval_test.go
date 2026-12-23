package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/retrievaleval"
	"github.com/YegorMy/minerva/model"
)

func TestSharedCLIAndExpectedManifestRoundTrip(t *testing.T) {
	base := filepath.Join(t.TempDir(), "baseline")
	args := []string{"--retrieval", "--profile", "B1", "--suite", "../../../testdata/eval/m0c/manifest.json", "--output", base, "--silent", "--revision", "test"}
	var out, stderr bytes.Buffer
	if code := run(context.Background(), args, &out, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	digests, err := expectedManifests(filepath.Join(base, "indexes.json"))
	if err != nil || len(digests) != 1 {
		t.Fatal(digests, err)
	}
	paired := filepath.Join(t.TempDir(), "paired")
	args = []string{"--retrieval", "--profile", "B3-contract", "--suite", "../../../testdata/eval/m0c/manifest.json", "--chunks", filepath.Join(base, "indexes.json"), "--output", paired, "--silent", "--revision", "test"}
	out.Reset()
	stderr.Reset()
	if code := run(context.Background(), args, &out, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatal("silent mode emitted progress")
	}
	b, err := os.ReadFile(filepath.Join(paired, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest eval.RunManifest
	if err = json.Unmarshal(b, &manifest); err != nil || manifest.Strategy != model.StrategyHybridRRFV1 || manifest.ChunkManifests["bilingual"] != digests["bilingual"] {
		t.Fatal("unpaired CLI report", err)
	}
	var summary map[string]any
	if json.Unmarshal(out.Bytes(), &summary) != nil {
		t.Fatal("stdout not one JSON result")
	}
	dense := filepath.Join(t.TempDir(), "dense")
	args = []string{"--retrieval", "--profile", "B3-contract", "--strategy", "dense-only-v1", "--suite", "../../../testdata/eval/m0c/manifest.json", "--chunks", filepath.Join(base, "indexes.json"), "--output", dense, "--silent"}
	out.Reset()
	stderr.Reset()
	if code := run(context.Background(), args, &out, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	b, err = os.ReadFile(filepath.Join(dense, "manifest.json"))
	if err != nil || json.Unmarshal(b, &manifest) != nil || manifest.Strategy != model.StrategyDenseOnlyV1 || manifest.ChunkManifests["bilingual"] != digests["bilingual"] {
		t.Fatal("dense CLI strategy or chunk identity missing", err)
	}
}

func TestRerankContractCLIAndQwenProfile(t *testing.T) {
	for _, strategy := range []string{"rerank-v1", "dense-rerank-v1"} {
		dir := filepath.Join(t.TempDir(), "rerank")
		var out, stderr bytes.Buffer
		args := []string{"--retrieval", "--profile", "B3-contract", "--strategy", strategy, "--suite", "../../../testdata/eval/m0c/manifest.json", "--output", dir, "--silent"}
		if code := run(context.Background(), args, &out, &stderr); code != 0 {
			t.Fatalf("%d %s", code, stderr.String())
		}
		b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest eval.RunManifest
		if json.Unmarshal(b, &manifest) != nil || manifest.Reranker == nil || manifest.Reranker.Provider != "fake" || manifest.SearchProfile == nil || manifest.SearchProfile.CandidatePolicy != strategy || manifest.RerankUsage == nil {
			t.Fatalf("rerank manifest: %s", b)
		}
	}
	e, details, err := configuredEmbedder(eval.ProfileB3Qwen, "../../../testdata/eval/m0c/qwen-omlx.example.json")
	if err != nil {
		t.Fatal(err)
	}
	p := e.Profile()
	if p.ID != "5de7d490a430f46bb45162513419997d7d77f738f3a3e9af13797767b9763037" {
		t.Fatal("Qwen preregistered profile identity drift", p.ID)
	}
	if p.Validate() != nil || p.Normalized || p.Metric != "cosine" || p.Dimensions != 4096 || p.MaxTokens != 40960 || p.QueryPrep != qwenQueryPrep || p.DocumentPrep != "" || !strings.Contains(p.ModelRevision, qwenWeights) || details.OutputDType != "float32-from-4bit-DWQ" {
		t.Fatalf("Qwen profile %+v %+v", p, details)
	}
	for _, bad := range []embeddingSettings{
		{BaseURL: "http://external.invalid/v1", Model: p.Model, ModelRevision: qwenRevision, WeightsSHA256: qwenWeights, ServerVersion: "0.7.2"},
		{BaseURL: "http://127.0.0.1:1/v1", Model: p.Model, ModelRevision: strings.Repeat("0", 40), WeightsSHA256: qwenWeights, ServerVersion: "0.7.2"},
	} {
		path := filepath.Join(t.TempDir(), "bad.json")
		b, _ := json.Marshal(bad)
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := configuredEmbedder(eval.ProfileB3Qwen, path); err == nil {
			t.Fatal("unaudited Qwen configuration accepted")
		}
	}
	rr, err := configuredReranker("../../../testdata/rerank/bge-reranker-omlx.example.json")
	if err != nil || rr.Profile().ID != "9fb994eb1bedbffdc900f64f1c4284eb2b575d5e13edb7c444e6c9ffc1f1c068" {
		t.Fatal("reranker freeze identity drift", err)
	}
	for strategy, want := range map[model.SearchStrategy]string{
		model.StrategyRerankV1:      "48d05f50f7933f3759335d6313c262b326f0aab594407e240d45dd8be842c18f",
		model.StrategyDenseRerankV1: "4edb756121479681a4c98e1693234bc1d986f9b14a732ef5b65559222782d00d",
	} {
		if got := eval.CandidateSearchProfile(p, rr.Profile(), strategy); got.ID != want {
			t.Fatalf("Qwen search profile %s drift: %s", strategy, got.ID)
		}
	}
}

func TestEmbeddingConfigurationIsExplicitAndDoesNotStoreKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	write := func(cfg any) {
		t.Helper()
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := embeddingSettings{BaseURL: "http://127.0.0.1:3999/v1", Model: "bge-m3-mlx-fp16", ModelRevision: strings.Repeat("a", 40), WeightsSHA256: strings.Repeat("b", 64), ServerVersion: "0.7.2"}
	write(cfg)
	e, details, err := configuredEmbedder(eval.ProfileB3BGE, path)
	if err != nil || e.Profile().Dimensions != 1024 || details.TruncationPolicy == "" || !strings.Contains(details.MetadataSource, "caller-declared") {
		t.Fatal("bad pinned BGE config", err)
	}
	cfg.ServerVersion = "unknown"
	write(cfg)
	if _, _, err = configuredEmbedder(eval.ProfileB3BGE, path); err == nil {
		t.Fatal("unverified server guard accepted")
	}
	cfg.ServerVersion = "0.7.2"
	cfg.BaseURL = "https://unselected.example/v1"
	write(cfg)
	if _, _, err = configuredEmbedder(eval.ProfileB3BGE, path); err == nil {
		t.Fatal("BGE sent to nonlocal endpoint")
	}
	t.Setenv("MINERVA_SYNTHETIC_TEST_KEY", "not-a-real-key")
	write(embeddingSettings{Model: "voyage-4", APIKeyEnv: "MINERVA_SYNTHETIC_TEST_KEY"})
	e, details, err = configuredEmbedder(eval.ProfileB3Voyage, path)
	if err != nil || e.Profile().ModelRevision != "upstream-unpinned" {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]any{e.Profile(), details})
	if strings.Contains(string(b), "not-a-real-key") {
		t.Fatal("key leaked into report metadata")
	}
	write(map[string]string{"model": "voyage-4", "api_key": "not-a-real-key"})
	if _, _, err = configuredEmbedder(eval.ProfileB3Voyage, path); err == nil || strings.Contains(err.Error(), "not-a-real-key") {
		t.Fatal("inline key accepted or leaked", err)
	}
}
