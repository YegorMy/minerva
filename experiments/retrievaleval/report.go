package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
)

type Check struct {
	Name string `json:"name"`
	Pass bool   `json:"pass"`
}

type Metrics struct {
	PartialSupport  *bool `json:"partial_support"`
	Hit             *bool `json:"hit"`
	CompleteSupport *bool `json:"complete_support"`
	CorrectAbsence  *bool `json:"correct_absence"`
}

type ReturnedSource struct {
	Source SourceKey       `json:"source"`
	Ref    model.SourceRef `json:"ref"`
}

type IndexBuild struct {
	Instance   string                   `json:"instance"`
	Generation model.GenerationManifest `json:"generation"`
}

type Result struct {
	RankMetrics        map[int]Metrics             `json:"rank_metrics,omitempty"`
	SearchMS           *float64                    `json:"search_ms,omitempty"`
	RerankDiagnostic   *RerankDiagnostic           `json:"rerank,omitempty"`
	PriorityDiagnostic *PriorityDiagnostic         `json:"identifier_priority,omitempty"`
	AbsentSupport      bool                        `json:"absent_support,omitempty"`
	EmptyResponse      *bool                       `json:"empty_response,omitempty"`
	ProviderUsage      *model.Usage                `json:"provider_usage,omitempty"`
	Builds             []IndexBuild                `json:"builds,omitempty"`
	Evidence           *model.SearchEvidenceResult `json:"evidence,omitempty"`
	CaseID             string                      `json:"case_id"`
	FamilyID           string                      `json:"family_id"`
	Split              string                      `json:"split"`
	Kind               string                      `json:"kind"`
	Language           string                      `json:"query_language,omitempty"`
	SourceLanguage     string                      `json:"source_language,omitempty"`
	Category           string                      `json:"category,omitempty"`
	Outcome            string                      `json:"outcome"` // passed|failed|measured|not_run|error
	ErrorCode          string                      `json:"error_code,omitempty"`
	Checks             []Check                     `json:"checks"`
	SearchStatus       string                      `json:"search_status,omitempty"`
	Route              string                      `json:"route,omitempty"`
	Truncated          bool                        `json:"truncated"`
	Returned           []ReturnedSource            `json:"returned,omitempty"`
	Metrics            Metrics                     `json:"metrics"`
	ElapsedMS          float64                     `json:"elapsed_ms"`
	Limitations        []string                    `json:"limitations"`
}

type RunManifest struct {
	Reranker        *model.RerankerProfile  `json:"reranker_profile,omitempty"`
	SearchProfile   *model.SearchProfile    `json:"search_profile,omitempty"`
	RerankUsage     *model.RerankUsage      `json:"rerank_usage,omitempty"`
	Strategy        model.SearchStrategy    `json:"strategy,omitempty"`
	ProviderDetails *EmbeddingRunDetails    `json:"provider_details,omitempty"`
	Mode            string                  `json:"mode,omitempty"`
	Embedding       *model.EmbeddingProfile `json:"embedding_profile,omitempty"`
	ChunkManifests  map[string]string       `json:"chunk_manifests,omitempty"`
	Schema          string                  `json:"schema"`
	RunID           string                  `json:"run_id"`
	SuiteID         string                  `json:"suite_id"`
	SuiteSHA256     string                  `json:"suite_sha256"`
	CasesSHA256     string                  `json:"cases_sha256"`
	Corpora         []CorpusSpec            `json:"corpora"`
	StartedAt       time.Time               `json:"started_at"`
	CodeRevision    string                  `json:"code_revision"`
	GoVersion       string                  `json:"go_version"`
	Platform        string                  `json:"platform"`
	Profile         string                  `json:"profile"`
	MaxItems        int                     `json:"max_items"`
	MaxTokens       *int                    `json:"max_tokens"`
	ProviderUsage   any                     `json:"provider_usage"`
	Limitations     []string                `json:"limitations"`
}

type Report struct {
	Indexes  []CorpusIndex `json:"indexes,omitempty"`
	Manifest RunManifest
	Cases    []Result
}

func newReport(s *Suite, revision string) Report {
	now := time.Now().UTC()
	return Report{Manifest: RunManifest{
		Schema: "minerva-eval-run-v1", RunID: now.Format("20060102T150405.000000000Z"), SuiteID: s.Manifest.ID,
		SuiteSHA256: s.ManifestSHA256, CasesSHA256: s.CasesSHA256, Corpora: s.Manifest.Corpora,
		StartedAt: now, CodeRevision: revision, GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Profile: "B0-fts5-literal", MaxItems: s.Manifest.Limit,
		Limitations: []string{"Synthetic source-only M0a; no answering model or semantic quality claim.", "B0 has an item limit, no token budget or continuation; not a token-matched hybrid comparison.", "Only selected fixture corpora were imported; no private databases were read.", "Latency includes per-case temporary import; RSS and index-size benchmarks are not measured."},
	}, Cases: []Result{}}
}

// Failed reports contract failures and incomplete runs, not measured B0 misses.
func (r Report) Failed() bool {
	for _, c := range r.Cases {
		if c.Outcome != "passed" && c.Outcome != "measured" {
			return true
		}
	}
	return len(r.Cases) == 0
}

func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Minerva synthetic evaluation\n\nSuite: `%s`. Profile: `%s`.\n\n", r.Manifest.SuiteID, r.Manifest.Profile)
	if r.Manifest.Strategy != "" {
		fmt.Fprintf(&b, "Query strategy: `%s`.\n\n", r.Manifest.Strategy)
	}
	status := "Completed"
	if r.Failed() {
		status = "Contract failures or incomplete checks"
	}
	fmt.Fprintf(&b, "Result: **%s**. Retrieval misses are measurements, not contract passes.\n\n", status)
	b.WriteString("| Case | Kind | Outcome | Checks passed | Hit | Complete support | Partial support | Correct absence |\n|---|---|---|---|---|---|---|---|\n")
	for _, c := range r.Cases {
		passed := 0
		for _, check := range c.Checks {
			if check.Pass {
				passed++
			}
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %d/%d | %s | %s | %s | %s |\n", c.CaseID, c.Kind, c.Outcome, passed, len(c.Checks), boolText(c.Metrics.Hit), boolText(c.Metrics.CompleteSupport), boolText(c.Metrics.PartialSupport), boolText(c.Metrics.CorrectAbsence))
	}
	hits, hitCases, complete, absent, absenceCases := 0, 0, 0, 0, 0
	for _, c := range r.Cases {
		if c.Outcome != "measured" {
			continue
		}
		if c.Metrics.Hit != nil {
			hitCases++
			if *c.Metrics.Hit {
				hits++
			}
		}
		if c.Metrics.CompleteSupport != nil && *c.Metrics.CompleteSupport {
			complete++
		}
		if c.Metrics.CorrectAbsence != nil {
			absenceCases++
			if *c.Metrics.CorrectAbsence {
				absent++
			}
		}
	}
	if r.Manifest.Profile == ProfileB3Contract {
		b.WriteString("\nRetrieval quality is unmeasured: this profile uses contract-only fake embeddings.\n")
	} else if r.Manifest.Mode == "shared-corpus-retrieval" {
		positives, failed := 0, 0
		for _, c := range r.Cases {
			if !c.AbsentSupport {
				positives++
			}
			if c.Outcome != "measured" && c.Outcome != "passed" {
				failed++
			}
		}
		fmt.Fprintf(&b, "\nExact-span support: hit %d/%d; complete support %d/%d. Failed/unrun cases retained in the denominator: %d. Absent-support probes are not answerability scores.\n", hits, positives, complete, positives, failed)
	} else {
		fmt.Fprintf(&b, "\nMeasured source-retrieval cases: hit %d/%d; complete support %d/%d; correct absence %d/%d.\n", hits, hitCases, complete, hitCases, absent, absenceCases)
	}
	if r.Manifest.Strategy == model.StrategyDenseIdentifierPriorityV1 {
		writePriorityMarkdown(&b, r.Cases)
	}
	if rerankStrategy(r.Manifest.Strategy) && r.Manifest.Profile != ProfileB3Contract {
		writeRerankMarkdown(&b, r.Cases)
	}
	b.WriteString("\nLimits and unmeasured work:\n\n")
	for _, l := range r.Manifest.Limitations {
		fmt.Fprintf(&b, "- %s\n", l)
	}
	b.WriteString("\nSee manifest.json for pinned inputs and cases.jsonl for per-case failures, routes and truncation.\n")
	return b.String()
}

func boolText(v *bool) string {
	if v == nil {
		return "unmeasured"
	}
	if *v {
		return "yes"
	}
	return "no"
}

// Write creates a new private report directory; existing paths are refused.
// Reports intentionally contain identifiers and outcomes, not source quotes.
func (r Report) Write(dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return fmt.Errorf("report directory must be a new writable path")
	}
	manifest, err := json.MarshalIndent(r.Manifest, "", "  ")
	if err != nil {
		return err
	}
	if len(r.Indexes) > 0 {
		indexes, err := json.MarshalIndent(r.Indexes, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "indexes.json"), append(indexes, '\n'), 0600); err != nil {
			return fmt.Errorf("cannot write complete report")
		}
	}
	var cases strings.Builder
	for _, c := range r.Cases {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		cases.Write(b)
		cases.WriteByte('\n')
	}
	for _, f := range []struct {
		name string
		data []byte
	}{{"manifest.json", append(manifest, '\n')}, {"cases.jsonl", []byte(cases.String())}, {"report.md", []byte(r.Markdown())}} {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0600); err != nil {
			return fmt.Errorf("cannot write complete report")
		}
	}
	return nil
}
