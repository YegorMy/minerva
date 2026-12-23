// Package evaluation wires the frozen E1 schedule to retrieval, answer execution
// and blinded human review. Questions and gold are never extraction inputs.
package evaluation

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/embed"
	embedconfig "github.com/YegorMy/minerva/embed/config"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/extract"
	"github.com/YegorMy/minerva/experiments/e1/harness"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
	rerankconfig "github.com/YegorMy/minerva/rerank/config"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

const ManifestSchema = "e1-g2/1"
const CasesSchema = "e1-evaluation-cases/1"
const ExtractorModel = "gpt-6.1-terra"
const AnswererModel = "gpt-6-luna"

var ErrInvalid = errors.New("e1 evaluation: invalid or incompatible artifact")

func invalid() error { return ErrInvalid }

type FilePin struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}
type SnapshotPin struct {
	ID             string `json:"id"`
	Dir            string `json:"dir"`
	ManifestSHA256 string `json:"manifest_sha256"`
}
type ExecutionPin struct {
	SourceCommit string `json:"source_commit"`
	BinarySHA256 string `json:"binary_sha256"`
}
type Case struct {
	ID         string   `json:"id"`
	FamilyID   string   `json:"family_id"`
	SnapshotID string   `json:"snapshot_id"`
	ContextIDs []string `json:"context_ids"`
	Question   string   `json:"question"`
}
type CasesFile struct {
	Schema string `json:"schema"`
	Cases  []Case `json:"cases"`
}
type Manifest struct {
	FinancialProtocol        string                  `json:"financial_protocol,omitempty"`
	Schema                   string                  `json:"schema"`
	Execution                ExecutionPin            `json:"execution"`
	OriginalSnapshot         string                  `json:"original_snapshot"`
	Snapshots                []SnapshotPin           `json:"snapshots"`
	Cases                    FilePin                 `json:"cases"`
	GoldSHA256               string                  `json:"gold_sha256"`
	Rubric                   FilePin                 `json:"rubric"`
	BlindSeed                string                  `json:"blind_seed_sha256"` // commitment only; secret seed stays outside reviewer packets
	BlindCitationPolicy      string                  `json:"blind_citation_policy"`
	Schedule                 []harness.CaseKey       `json:"schedule"`
	ExtractionFreeze         FilePin                 `json:"extraction_freeze"`
	ExtractionProfile        runner.Profile          `json:"extraction_profile"`
	EmbeddingSettings        FilePin                 `json:"embedding_settings"`
	EmbeddingProfile         model.EmbeddingProfile  `json:"embedding_profile"`
	RerankerSettings         FilePin                 `json:"reranker_settings"`
	RerankerProfile          model.RerankerProfile   `json:"reranker_profile"`
	SearchProfile            model.SearchProfile     `json:"search_profile"`
	Projection               model.ProjectionProfile `json:"projection"`
	DensePolicy              string                  `json:"dense_policy"`
	EmbeddingBatchSize       int                     `json:"embedding_batch_size"`
	IndexTimeoutMS           int                     `json:"index_timeout_ms"`
	RetrievalTimeoutMS       int                     `json:"retrieval_timeout_ms"`
	PackingVersion           string                  `json:"packing_version"`
	MemoryBytes              int                     `json:"memory_bytes"`
	AnswerSettings           FilePin                 `json:"answer_settings"`
	AnswerProfile            runner.Profile          `json:"answer_profile"`
	AnswerInstructionsSHA256 string                  `json:"answer_instructions_sha256"`
	AnswerSchemaSHA256       string                  `json:"answer_schema_sha256"`
	AnswerMaxAttempts        int                     `json:"answer_max_attempts"`
	AnswerTimeoutMS          int                     `json:"answer_timeout_ms"`
	AnswerConcurrency        int                     `json:"answer_concurrency"`
	AnswerBackoffMS          []int                   `json:"answer_backoff_ms"`
	ProtocolErrorPolicy      string                  `json:"protocol_error_policy"`
	PriceTable               FilePin                 `json:"price_table"`
	PriceKey                 string                  `json:"price_key"` // answerer tariff; extraction has its own frozen key
	LedgerPath               string                  `json:"ledger_path,omitempty"`
	CeilingUSD               string                  `json:"ceiling_usd"`
}

// Loaded holds only source/question inputs. Load never opens gold, runs a model,
// reads credentials or creates a file. It constructs local adapters without calls.
type Loaded struct {
	Manifest       Manifest
	SHA256         string
	Dir            string
	Cases          map[string]Case
	Snapshots      map[string]*harness.Snapshot
	Exports        map[string]*artifact.Export
	Extract        *extract.LoadedFreeze
	AnswerSettings []byte
	PriceBytes     []byte
	Rubric         []byte
	Embedder       embed.Embedder
	Reranker       rerank.Reranker
}

func resolve(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}
func readPin(base string, p FilePin, max int64) ([]byte, error) {
	if p.Path == "" || !artifact.IsSHA256(p.SHA256) {
		return nil, invalid()
	}
	b, err := artifact.ReadFileLimited(resolve(base, p.Path), max)
	if err != nil {
		return nil, err
	}
	if artifact.SHA256Hex(b) != p.SHA256 {
		return nil, invalid()
	}
	return b, nil
}

// RunnerProfile builds public HTTP profile metadata without reading credentials
// or making requests. Load binds the two chosen models to their distinct roles.
func RunnerProfile(raw []byte) (runner.Profile, error) {
	s, err := runnerconfig.Parse(raw)
	if err != nil {
		return runner.Profile{}, err
	}
	if s.Provider != runnerconfig.ProviderOpenAICompatible || strings.TrimRight(s.BaseURL, "/") != "https://api.openai.com/v1" || (s.Model != ExtractorModel && s.Model != AnswererModel) || s.ReasoningEffort != "high" || s.SchemaMode != runner.SchemaModePrompt {
		return runner.Profile{}, invalid()
	}
	b, err := runnerconfig.New(s, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "profile-only-no-call", true }})
	if err != nil {
		return runner.Profile{}, err
	}
	return b.Profile(), nil
}

func Load(path string) (*Loaded, error) {
	b, err := artifact.ReadFileLimited(path, 4<<20)
	if err != nil {
		return nil, err
	}
	l := &Loaded{SHA256: artifact.SHA256Hex(b), Dir: filepath.Dir(path), Cases: map[string]Case{}, Snapshots: map[string]*harness.Snapshot{}, Exports: map[string]*artifact.Export{}}
	m := &l.Manifest
	if err = artifact.DecodeStrict(b, m); err != nil {
		return nil, err
	}
	if m.Schema != ManifestSchema || m.BlindCitationPolicy != "current-part-context-no-sufficiency/1" || m.OriginalSnapshot == "" || len(m.Snapshots) == 0 || len(m.Schedule) == 0 || !artifact.IsSHA256(m.GoldSHA256) || !artifact.IsSHA256(m.BlindSeed) || !artifact.IsSHA256(m.Execution.BinarySHA256) {
		return nil, invalid()
	}
	commit, err := hex.DecodeString(m.Execution.SourceCommit)
	if err != nil || len(commit) != 20 || hex.EncodeToString(commit) != m.Execution.SourceCommit {
		return nil, invalid()
	}
	if m.DensePolicy != "cosine-fullscan-id-tie/1" || m.PackingVersion != harness.PayloadVersion || m.MemoryBytes != 8192 || m.AnswerMaxAttempts != 3 || m.AnswerTimeoutMS != 300000 || m.AnswerConcurrency != 2 || !reflect.DeepEqual(m.AnswerBackoffMS, []int{10000, 30000, 90000}) || m.ProtocolErrorPolicy != "retry-within-max3-first-valid-count-all/1" {
		return nil, invalid()
	}
	if m.EmbeddingBatchSize != harness.DenseBatchSize || m.IndexTimeoutMS != 300000 || m.RetrievalTimeoutMS != 300000 || !reflect.DeepEqual(m.Projection, retrieval.DefaultProjection()) {
		return nil, invalid()
	}
	if _, err = retrieval.NewProjector(m.Projection); err != nil {
		return nil, err
	}
	if m.SearchProfile.Validate() != nil || m.SearchProfile.CandidatePolicy != model.CandidatePolicyDenseRerankV1 || m.SearchProfile.DenseTopK != 50 || m.SearchProfile.LexicalTopK != 0 || m.SearchProfile.MaxPairs != 50 || m.SearchProfile.ID != model.SearchProfileID(m.SearchProfile) {
		return nil, invalid()
	}
	instructions, schema := harness.AnswerProtocol()
	if m.AnswerInstructionsSHA256 != artifact.SHA256Hex([]byte(instructions)) || m.AnswerSchemaSHA256 != artifact.SHA256Hex(schema) {
		return nil, invalid()
	}
	for _, pin := range m.Snapshots {
		if pin.ID == "" || pin.Dir == "" || l.Snapshots[pin.ID] != nil {
			return nil, invalid()
		}
		dir := resolve(l.Dir, pin.Dir)
		ex, err := artifact.ReadExport(dir)
		if err != nil {
			return nil, err
		}
		if ex.ManifestSHA256 != pin.ManifestSHA256 || ex.Manifest.SnapshotID != pin.ID {
			return nil, invalid()
		}
		snap, err := harness.OpenSnapshot(dir)
		if err != nil {
			return nil, err
		}
		l.Snapshots[pin.ID] = snap
		l.Exports[pin.ID] = ex
	}
	if l.Snapshots[m.OriginalSnapshot] == nil {
		return nil, invalid()
	}
	caseBytes, err := readPin(l.Dir, m.Cases, 8<<20)
	if err != nil {
		return nil, err
	}
	var cf CasesFile
	if err = artifact.DecodeStrict(caseBytes, &cf); err != nil {
		return nil, err
	}
	if cf.Schema != CasesSchema || len(cf.Cases) == 0 {
		return nil, invalid()
	}
	for _, c := range cf.Cases {
		if c.ID == "" || l.Cases[c.ID].ID != "" || c.FamilyID == "" || strings.TrimSpace(c.Question) == "" || !utf8.ValidString(c.Question) || len(c.Question) > harness.MaxQuestionBytes || len(c.ContextIDs) == 0 || l.Snapshots[c.SnapshotID] == nil {
			return nil, invalid()
		}
		// Scope is the complete declared family in this snapshot, never gold-selected spans.
		var want []string
		for _, ec := range l.Exports[c.SnapshotID].Manifest.Contexts {
			if ec.FamilyID == c.FamilyID {
				want = append(want, ec.ContextID)
			}
		}
		got := append([]string(nil), c.ContextIDs...)
		sort.Strings(want)
		sort.Strings(got)
		if !reflect.DeepEqual(want, got) {
			return nil, invalid()
		}
		l.Cases[c.ID] = c
	}
	if _, err = harness.CompleteOutcomes(m.Schedule, nil); err != nil {
		return nil, err
	}
	seen := map[string]map[string]bool{}
	for _, k := range m.Schedule {
		if l.Cases[k.CaseID].ID == "" || (k.ReplicateID != "r0" && k.ReplicateID != "r1") || (k.Arm == "C" && k.ReplicateID != "r0") {
			return nil, invalid()
		}
		if seen[k.CaseID] == nil {
			seen[k.CaseID] = map[string]bool{}
		}
		if k.ReplicateID == "r0" {
			seen[k.CaseID][k.Arm] = true
		}
	}
	for id := range l.Cases {
		if len(seen[id]) != 3 {
			return nil, invalid()
		}
	}
	if _, err = readPin(l.Dir, m.ExtractionFreeze, 4<<20); err != nil {
		return nil, err
	}
	l.Extract, err = extract.LoadFreeze(resolve(l.Dir, m.ExtractionFreeze.Path))
	if err != nil {
		return nil, err
	}
	// Every scheduled replicate must exist for every source segment in scope.
	contexts := map[string]artifact.ExportContext{}
	for _, c := range l.Exports[m.OriginalSnapshot].Manifest.Contexts {
		contexts[c.ContextID] = c
	}
	for _, key := range m.Schedule {
		if key.Arm == "C" {
			continue
		}
		for _, id := range l.Cases[key.CaseID].ContextIDs {
			c, ok := contexts[id]
			if !ok {
				return nil, invalid()
			}
			for _, s := range c.Segments {
				reps := []string{"r0"}
				for _, r := range l.Extract.Replication {
					if r.SegmentID == s.SegmentID {
						reps = r.ReplicateIDs
						break
					}
				}
				found := false
				for _, r := range reps {
					if r == key.ReplicateID {
						found = true
					}
				}
				if !found {
					return nil, invalid()
				}
			}
		}
	}
	profile, err := RunnerProfile(l.Extract.Settings)
	if err != nil || profile.Model != ExtractorModel || !reflect.DeepEqual(profile, m.ExtractionProfile) || l.Extract.PriceKey != "openai/"+profile.Model {
		return nil, invalid()
	}
	l.AnswerSettings, err = readPin(l.Dir, m.AnswerSettings, 64<<10)
	if err != nil {
		return nil, err
	}
	profile, err = RunnerProfile(l.AnswerSettings)
	if err != nil || profile.Model != AnswererModel || !reflect.DeepEqual(profile, m.AnswerProfile) || m.PriceKey != "openai/"+profile.Model {
		return nil, invalid()
	}
	// Both roles share the same table, ledger and ceiling, but use model-bound
	// tariff keys. The answerer must never be charged under the extractor's key.
	l.PriceBytes, err = readPin(l.Dir, m.PriceTable, 1<<20)
	if err != nil {
		return nil, err
	}
	if m.PriceTable.SHA256 != l.Extract.PriceSHA256 || m.CeilingUSD != l.Extract.Budget.CeilingUSD {
		return nil, invalid()
	}
	if m.FinancialProtocol != l.Extract.FinancialProtocol {
		return nil, invalid()
	}
	if m.FinancialProtocol == artifact.FinancialProtocol {
		if m.LedgerPath != "" {
			return nil, invalid()
		}
	} else if resolve(l.Dir, m.LedgerPath) != resolve(l.Extract.Dir, l.Extract.Budget.LedgerPath) {
		return nil, invalid()
	}
	if _, ok := l.Extract.PriceTable.Models[m.PriceKey]; !ok {
		return nil, invalid()
	}
	l.Rubric, err = readPin(l.Dir, m.Rubric, 64<<10)
	if err != nil || len(bytes.TrimSpace(l.Rubric)) == 0 {
		return nil, invalid()
	}
	eb, err := readPin(l.Dir, m.EmbeddingSettings, 64<<10)
	if err != nil {
		return nil, err
	}
	es, err := embedconfig.Parse(eb)
	if err != nil || es.Hosted() || es.APIKeyEnv != "" {
		return nil, invalid()
	}
	l.Embedder, err = embedconfig.New(es, embedconfig.Options{})
	if err != nil {
		return nil, err
	}
	rb, err := readPin(l.Dir, m.RerankerSettings, 64<<10)
	if err != nil {
		return nil, err
	}
	rs, err := rerankconfig.Parse(rb)
	if err != nil || rs.Hosted() || rs.APIKeyEnv != "" {
		return nil, invalid()
	}
	l.Reranker, err = rerankconfig.New(rs, rerankconfig.Options{})
	if err != nil {
		return nil, err
	}
	if m.EmbeddingProfile.Validate() != nil || m.RerankerProfile.Validate() != nil || m.EmbeddingProfile.ID != model.EmbeddingProfileID(l.Embedder.Profile()) || m.RerankerProfile.ID != model.RerankerProfileID(l.Reranker.Profile()) || !reflect.DeepEqual(m.EmbeddingProfile, l.Embedder.Profile()) || !reflect.DeepEqual(m.RerankerProfile, l.Reranker.Profile()) {
		return nil, invalid()
	}
	if err = retrieval.ValidateRerankBinding(l.Embedder, l.Reranker, m.SearchProfile); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Loaded) String() string {
	return fmt.Sprintf("e1 manifest %s (%d cases, %d scheduled rows)", l.SHA256, len(l.Cases), len(l.Manifest.Schedule))
}
