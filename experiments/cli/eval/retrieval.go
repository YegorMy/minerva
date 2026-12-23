package eval

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/openaicompat"
	"github.com/YegorMy/minerva/embed/voyage"
	"github.com/YegorMy/minerva/experiments/retrievaleval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
	rrconfig "github.com/YegorMy/minerva/rerank/config"
)

const qwenQueryPrep = "Instruct: Given a query, retrieve relevant passages from conversation history that answer the query.\nQuery: "
const qwenRevision = "885642d6b98742ea03b77a1673579c92ca961efd"
const qwenWeights = "c0a6f22bbf4ce303bd3c333841bbcf5b8ebd3669495a457326a0515ad0fe0e46"

// Configuration contains public model metadata and env-var NAMES, never keys.
// The BGE profile is deliberately limited to the server contract we verified.
type embeddingSettings struct {
	BaseURL       string `json:"base_url,omitempty"`
	Model         string `json:"model"`
	ModelRevision string `json:"model_revision,omitempty"`
	WeightsSHA256 string `json:"weights_sha256,omitempty"`
	ServerVersion string `json:"server_version,omitempty"`
	APIKeyEnv     string `json:"api_key_env,omitempty"`
}

func readJSONFile(path string, limit int64, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.New("cannot open configuration")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return errors.New("invalid configuration file")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return errors.New("configuration exceeds limit")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid configuration schema")
	}
	return nil
}

func expectedManifests(path string) (map[string]string, error) {
	var indexes []eval.CorpusIndex
	if err := readJSONFile(path, 128<<20, &indexes); err != nil {
		return nil, err
	}
	if len(indexes) == 0 || len(indexes) > 32 {
		return nil, errors.New("invalid manifest count")
	}
	out := map[string]string{}
	for _, index := range indexes {
		m := index.Manifest
		if index.ErrorCode != "" || index.CorpusID == "" || out[index.CorpusID] != "" || !model.ValidSHA256Hex(m.SHA256) || m.Validate() != nil {
			return nil, errors.New("invalid expected chunk manifest")
		}
		out[index.CorpusID] = m.SHA256
	}
	return out, nil
}

func configuredEmbedder(profile, path string) (embed.Embedder, *eval.EmbeddingRunDetails, error) {
	var cfg embeddingSettings
	if err := readJSONFile(path, 64<<10, &cfg); err != nil {
		return nil, nil, err
	}
	if cfg.Model == "" {
		return nil, nil, errors.New("model is required")
	}
	if cfg.APIKeyEnv != "" && !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(cfg.APIKeyEnv) {
		return nil, nil, errors.New("invalid key environment name")
	}
	if profile == eval.ProfileB3BGE || profile == eval.ProfileB3Qwen {
		u, err := url.Parse(cfg.BaseURL)
		if err != nil {
			return nil, nil, errors.New("invalid local endpoint")
		}
		ip := net.ParseIP(u.Hostname())
		if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, nil, errors.New("local embedding endpoint must be loopback")
		}
		if cfg.ServerVersion != "0.7.2" || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(cfg.ModelRevision) || !model.ValidSHA256Hex(cfg.WeightsSHA256) {
			return nil, nil, errors.New("local profile requires pinned checkpoint, weights and verified oMLX 0.7.2")
		}
		if profile == eval.ProfileB3Qwen {
			if cfg.Model != "Qwen3-Embedding-8B-4bit-DWQ" || cfg.ModelRevision != qwenRevision || cfg.WeightsSHA256 != qwenWeights {
				return nil, nil, errors.New("Qwen requires the audited Qwen3-Embedding-8B-4bit-DWQ checkpoint and weights")
			}
			rev := "hf:mlx-community/Qwen3-Embedding-8B-4bit-DWQ@" + qwenRevision + ";weights:" + qwenWeights + ";4bit-DWQ-group64;omlx:0.7.2;usage-guard:40960-v1;input-runes:8192"
			// Quantized oMLX output is not reliably unit length. Cosine consumes
			// the original finite, nonzero vectors without a unit-norm promise.
			e, err := openaicompat.New(openaicompat.Config{BaseURL: cfg.BaseURL, Provider: "omlx-openai-compat@1", Model: cfg.Model, ModelRevision: rev, Dimensions: 4096, Normalized: false, Tokenizer: "qwen3@" + qwenRevision, MaxTokens: 40960, MaxInputRunes: 8192, TruncationTokens: 40960, QueryPrep: qwenQueryPrep, APIKeyEnv: cfg.APIKeyEnv})
			return e, &eval.EmbeddingRunDetails{Adapter: "openaicompat@1", OutputDType: "float32-from-4bit-DWQ", InputTypePolicy: "fixed-instruction-query-only;documents-unprefixed;lasttoken-EOS", TruncationPolicy: "post-truncation-usage-strictly-below-40960", ServerVersion: cfg.ServerVersion, MetadataSource: "caller-declared; checkpoint, weights and server version are not remotely attested"}, err
		}
		revision := "hf:" + cfg.ModelRevision + ";weights:" + cfg.WeightsSHA256 + ";fp16;omlx:" + cfg.ServerVersion + ";usage-guard:8192-v1"
		e, err := openaicompat.New(openaicompat.Config{BaseURL: cfg.BaseURL, Provider: "omlx-openai-compat@1", Model: cfg.Model, ModelRevision: revision, Dimensions: 1024, Normalized: true, Tokenizer: "xlm-roberta@" + cfg.ModelRevision, MaxTokens: 8192, MaxInputRunes: 4095, TruncationTokens: 8192, APIKeyEnv: cfg.APIKeyEnv})
		return e, &eval.EmbeddingRunDetails{Adapter: "openaicompat@1", OutputDType: "float32-from-fp16", InputTypePolicy: "no-prefix", TruncationPolicy: "post-truncation-usage-strictly-below-8192", ServerVersion: cfg.ServerVersion, MetadataSource: "caller-declared; checkpoint, weights and server version are not remotely attested"}, err
	}
	if profile == eval.ProfileB3Voyage {
		if cfg.Model != "voyage-4" || cfg.BaseURL != "" || cfg.ModelRevision != "" || cfg.WeightsSHA256 != "" || cfg.ServerVersion != "" {
			return nil, nil, errors.New("Voyage requires voyage-4 and the official upstream endpoint")
		}
		e, err := voyage.New(voyage.Config{Model: cfg.Model, Dimensions: 1024, APIKeyEnv: cfg.APIKeyEnv})
		return e, &eval.EmbeddingRunDetails{Adapter: "voyage@1", OutputDType: "float32", InputTypePolicy: "query-or-document-by-kind", TruncationPolicy: "server-truncation-false"}, err
	}
	return nil, nil, errors.New("profile does not accept an embedding configuration")
}

func configuredReranker(path string) (rerank.Reranker, error) {
	s, err := rrconfig.Read(path)
	if err != nil {
		return nil, err
	}
	// This experiment admits only the audited local adapter. It deliberately
	// offers no hosted override for candidate source-text transmission.
	return rrconfig.New(s, rrconfig.Options{})
}

func writableReportParent(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".minerva-eval-output-check-*")
	if err != nil {
		return errors.New("output parent is not writable")
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil || removeErr != nil {
		return errors.New("cannot prepare output parent")
	}
	return nil
}
