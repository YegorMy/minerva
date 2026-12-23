package harness

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
)

const DenseIndexSchema = "e1-dense-index/1"

// DenseIndex is an experiment projection of whole admitted units. It does not write
// derived records into canonical storage. CorpusSHA256 binds text, metadata and refs.
type DenseIndex struct {
	Schema               string                 `json:"schema"`
	Profile              model.EmbeddingProfile `json:"profile"`
	CorpusSHA256         string                 `json:"corpus_sha256"`
	Units                []Unit                 `json:"units"`
	Vectors              [][]float32            `json:"vectors"`
	Usage                model.Usage            `json:"usage"`
	EmbeddingInvocations int                    `json:"embedding_invocations"`
	ElapsedMS            int64                  `json:"elapsed_ms"`
}

func canonicalUnits(units []Unit) ([]Unit, error) {
	out := make([]Unit, len(units))
	for i, u := range units {
		if _, err := item(u); err != nil {
			return nil, err
		}
		out[i] = cloneUnit(u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	for i := 1; i < len(out); i++ {
		if out[i-1].ID == out[i].ID {
			return nil, invalid()
		}
	}
	return out, nil
}

func unitDigest(units []Unit, profile model.EmbeddingProfile) (string, error) {
	return artifact.HashArray(DenseIndexSchema, model.EmbeddingProfileID(profile), units)
}

// DenseKey identifies a projection before any model call, including all metadata and refs.
func DenseKey(units []Unit, profile model.EmbeddingProfile) (string, error) {
	if profile.Validate() != nil || profile.Metric != "cosine" {
		return "", invalid()
	}
	u, err := canonicalUnits(units)
	if err != nil {
		return "", err
	}
	return unitDigest(u, profile)
}

func checkEmbedding(e embed.Embedder, expected model.EmbeddingProfile) error {
	if e == nil || expected.Validate() != nil || expected.Metric != "cosine" {
		return invalid()
	}
	p := e.Profile()
	if p.Validate() != nil || model.EmbeddingProfileID(p) != model.EmbeddingProfileID(expected) {
		return invalid()
	}
	return nil
}

func vectorNorm(v []float32, p model.EmbeddingProfile) (float64, error) {
	if len(v) != p.Dimensions {
		return 0, invalid()
	}
	var n float64
	for _, x := range v {
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, invalid()
		}
		n += f * f
	}
	n = math.Sqrt(n)
	if n == 0 || (p.Normalized && math.Abs(n-1) > 1e-3) {
		return 0, invalid()
	}
	return n, nil
}

func addKnown(a, b *int64) *int64 {
	if a == nil || b == nil {
		return nil
	}
	n := *a + *b
	if *a < 0 || *b < 0 || n < 0 {
		return nil
	}
	return &n
}
func addEmbedUsage(a, b model.Usage) model.Usage {
	return model.Usage{Calls: addKnown(a.Calls, b.Calls), InputTokens: addKnown(a.InputTokens, b.InputTokens)}
}

// BuildDense embeds only Unit.Text, in stable ID order and batches of at most 32.
// An error returns usage accumulated through the failing invocation, never a usable
// partial index. Unknown usage stays unknown. No provider fallback or retry occurs here.
const DenseBatchSize = 32

func BuildDense(ctx context.Context, units []Unit, e embed.Embedder, p model.EmbeddingProfile) (out DenseIndex, err error) {
	start := time.Now()
	defer func() { out.ElapsedMS = time.Since(start).Milliseconds() }()
	z := int64(0)
	out.Usage = model.Usage{Calls: &z, InputTokens: &z}
	if err = checkEmbedding(e, p); err != nil {
		return
	}
	if out.Units, err = canonicalUnits(units); err != nil {
		return
	}
	p.ID = model.EmbeddingProfileID(p)
	out.Profile = p
	if out.CorpusSHA256, err = unitDigest(out.Units, p); err != nil {
		return
	}
	out.Vectors = make([][]float32, 0, len(units))
	for offset := 0; offset < len(out.Units); offset += DenseBatchSize {
		if err = ctx.Err(); err != nil {
			return
		}
		if err = checkEmbedding(e, p); err != nil {
			return
		}
		end := min(offset+DenseBatchSize, len(out.Units))
		texts := make([]string, end-offset)
		for i := range texts {
			texts[i] = p.DocumentPrep + out.Units[offset+i].Text
		}
		out.EmbeddingInvocations++
		var vectors [][]float32
		var usage model.Usage
		vectors, usage, err = e.Embed(ctx, embed.KindDocument, texts)
		out.Usage = addEmbedUsage(out.Usage, usage)
		if err != nil {
			return
		}
		if err = checkEmbedding(e, p); err != nil {
			return
		}
		if len(vectors) != len(texts) {
			err = invalid()
			return
		}
		for _, v := range vectors {
			if _, err = vectorNorm(v, p); err != nil {
				return
			}
			out.Vectors = append(out.Vectors, append([]float32(nil), v...))
		}
	}
	out.Schema = DenseIndexSchema
	return
}

// ValidateDense binds a cached projection to the independently read live units and
// the frozen profile. The outer artifact hash must also be checked by its loader.
func ValidateDense(index DenseIndex, units []Unit, p model.EmbeddingProfile) error {
	want, err := canonicalUnits(units)
	if err != nil {
		return err
	}
	sha, err := unitDigest(want, p)
	if err != nil {
		return err
	}
	if p.Validate() != nil || p.Metric != "cosine" || index.Schema != DenseIndexSchema || index.Profile.Validate() != nil || model.EmbeddingProfileID(index.Profile) != model.EmbeddingProfileID(p) || index.CorpusSHA256 != sha || len(index.Units) != len(index.Vectors) {
		return invalid()
	}
	actual, err := unitDigest(index.Units, p)
	if err != nil || actual != sha {
		return invalid()
	}
	for _, v := range index.Vectors {
		if _, err = vectorNorm(v, p); err != nil {
			return err
		}
	}
	return nil
}

type RetrievalResult struct {
	Packed            Packed            `json:"packed"`
	DenseIDs          []string          `json:"dense_ids"`
	DenseScores       []float64         `json:"dense_scores"`
	RerankScores      []float64         `json:"rerank_scores"`
	QueryUsage        model.Usage       `json:"query_usage"`
	RerankUsage       model.RerankUsage `json:"rerank_usage"`
	QueryInvocations  int               `json:"query_invocations"`
	RerankInvocations int               `json:"rerank_invocations"`
	ElapsedMS         int64             `json:"elapsed_ms"`
}

// Retrieve performs one exact cosine ranking over the scoped experiment units,
// keeps dense top50 (ID tie-break), reranks their text, then packs whole units into
// 8192 bytes. There is no lexical route, query rewrite, refill or five-hit cutoff.
// This deterministic dense scan avoids sqlite-vec's unspecified boundary ties.
func Retrieve(ctx context.Context, index DenseIndex, question string, e embed.Embedder, r rerank.Reranker, p model.SearchProfile) (out RetrievalResult, err error) {
	start := time.Now()
	defer func() { out.ElapsedMS = time.Since(start).Milliseconds() }()
	z := int64(0)
	out.QueryUsage = model.Usage{Calls: &z, InputTokens: &z}
	out.RerankUsage = model.RerankUsage{Calls: &z, TotalTokens: &z, InputTokens: &z}
	if strings.TrimSpace(question) == "" || !utf8.ValidString(question) || len(question) > MaxQuestionBytes || p.Validate() != nil || p.CandidatePolicy != model.CandidatePolicyDenseRerankV1 || p.DenseTopK != 50 || p.LexicalTopK != 0 || p.MaxPairs != 50 || r == nil {
		return out, invalid()
	}
	if err = checkEmbedding(e, index.Profile); err != nil {
		return
	}
	rp := r.Profile()
	if rp.Validate() != nil || p.EmbeddingProfileID != model.EmbeddingProfileID(index.Profile) || p.RerankerProfileID != model.RerankerProfileID(rp) {
		return out, invalid()
	}
	if err = ValidateDense(index, index.Units, index.Profile); err != nil {
		return
	}
	if err = ctx.Err(); err != nil {
		return
	}
	if len(index.Units) == 0 {
		out.Packed, err = Pack(nil, nil, MaxMemoryBytes)
		return
	}
	out.QueryInvocations = 1
	var q [][]float32
	q, out.QueryUsage, err = e.Embed(ctx, embed.KindQuery, []string{index.Profile.QueryPrep + question})
	if err != nil {
		return
	}
	if err = checkEmbedding(e, index.Profile); err != nil {
		return
	}
	if len(q) != 1 {
		return out, invalid()
	}
	qn, e2 := vectorNorm(q[0], index.Profile)
	if e2 != nil {
		return out, e2
	}
	type scored struct {
		pos   int
		score float64
	}
	order := make([]scored, len(index.Units))
	for i, v := range index.Vectors {
		if err = ctx.Err(); err != nil {
			return
		}
		vn, _ := vectorNorm(v, index.Profile)
		var dot float64
		for j, x := range v {
			dot += float64(x) * float64(q[0][j])
		}
		order[i] = scored{i, dot / (qn * vn)}
	}
	sort.Slice(order, func(i, j int) bool {
		if order[i].score != order[j].score {
			return order[i].score > order[j].score
		}
		return index.Units[order[i].pos].ID < index.Units[order[j].pos].ID
	})
	order = order[:min(len(order), MaxCandidates)]
	units := make([]Unit, len(order))
	texts := make([]string, len(order))
	for i, s := range order {
		units[i] = index.Units[s.pos]
		texts[i] = units[i].Text
		out.DenseIDs = append(out.DenseIDs, units[i].ID)
		out.DenseScores = append(out.DenseScores, s.score)
	}
	if model.RerankerProfileID(r.Profile()) != p.RerankerProfileID {
		return out, invalid()
	}
	out.RerankInvocations = 1
	out.RerankScores, out.RerankUsage, err = r.Rerank(ctx, question, texts)
	if err != nil {
		return
	}
	if model.RerankerProfileID(r.Profile()) != p.RerankerProfileID || out.RerankUsage.Validate() != nil {
		return out, invalid()
	}
	if err = ctx.Err(); err != nil {
		return
	}
	out.Packed, err = Pack(units, out.RerankScores, MaxMemoryBytes)
	return
}
