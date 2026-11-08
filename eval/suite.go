// Package eval runs synthetic, isolated checks of Minerva's public API.
// Corpus files are the only suite inputs passed to Minerva. Gold stays here.
package eval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

const SuiteSchema = "minerva-eval-suite-v1"
const maxMetadata = 4 << 20
const maxCorpus = 16 << 20

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$`)

type Manifest struct {
	Schema    string       `json:"schema"`
	ID        string       `json:"id"`
	Synthetic bool         `json:"synthetic"`
	Corpora   []CorpusSpec `json:"corpora"`
	Cases     string       `json:"cases"`
	Limit     int          `json:"limit"`
}

type CorpusSpec struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Origin   string `json:"origin"`
	Space    string `json:"space"`
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
}

// SupportSpan pins the exact UTF-8 source bytes needed to support a query.
type SupportSpan struct {
	Part  int    `json:"part"`
	Start int    `json:"utf8_start"`
	End   int    `json:"utf8_end"`
	Text  string `json:"text"`
}

// SourceKey uses provider identities, not implementation-generated event IDs.
type SourceKey struct {
	Span         *SupportSpan `json:"span,omitempty"`
	Conversation string       `json:"conversation"`
	Event        string       `json:"event"`
	Locator      string       `json:"locator,omitempty"`
}

type Quote struct {
	Source SourceKey `json:"source"`
	Part   int       `json:"part"`
	Start  int       `json:"start"`
	End    int       `json:"end"`
	Text   string    `json:"text"`
}

type BranchEvent struct {
	Event  string `json:"event"`
	Parent string `json:"parent"`
}

type Branch struct {
	Conversation string        `json:"conversation"`
	ActiveLeaf   string        `json:"active_leaf"`
	Events       []BranchEvent `json:"events"`
}

type Case struct {
	ID             string        `json:"id"`
	Family         string        `json:"family_id"`
	Split          string        `json:"split"`
	Kind           string        `json:"kind"`
	Corpus         string        `json:"corpus"`
	OtherCorpus    string        `json:"other_corpus,omitempty"`
	Query          string        `json:"query,omitempty"`
	Language       string        `json:"query_language,omitempty"`
	SourceLanguage string        `json:"source_language,omitempty"`
	Category       string        `json:"category,omitempty"`
	Supports       [][]SourceKey `json:"supports,omitempty"`
	NoMatch        bool          `json:"no_match,omitempty"`
	Quote          *Quote        `json:"quote,omitempty"`
	Branch         *Branch       `json:"branch,omitempty"`
	RevisedCorpus  string        `json:"revised_corpus,omitempty"`
}

type Corpus struct {
	Spec CorpusSpec
	Data []byte
}

// Suite is a verified in-memory snapshot. Run copies only Corpus.Data to its
// temporary source directories, so changes to input files cannot alter a run.
type Suite struct {
	Manifest       Manifest
	Cases          []Case
	Corpora        map[string]Corpus
	ManifestSHA256 string
	CasesSHA256    string
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func decode(b []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON schema")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("trailing JSON data")
	}
	return nil
}

func readBounded(root *os.Root, path string, limit int64) ([]byte, error) {
	if !filepath.IsLocal(path) {
		return nil, fmt.Errorf("suite path must be relative and confined")
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open suite file")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("suite input must be a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read suite file")
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("suite file exceeds size limit")
	}
	return b, nil
}

// Load validates a synthetic suite without opening any Minerva database or
// calling a model. Relative input paths are confined to the manifest directory.
func Load(ctx context.Context, path string) (*Suite, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("cannot open suite directory")
	}
	defer root.Close()
	b, err := readBounded(root, filepath.Base(path), maxMetadata)
	if err != nil {
		return nil, err
	}
	s := &Suite{Corpora: map[string]Corpus{}, ManifestSHA256: digest(b)}
	if err := decode(b, &s.Manifest); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	m := s.Manifest
	if m.Schema != SuiteSchema || !identifier.MatchString(m.ID) || !m.Synthetic {
		return nil, fmt.Errorf("a versioned, explicitly synthetic suite is required")
	}
	if len(m.Corpora) == 0 || len(m.Corpora) > 32 || m.Limit < 1 || m.Limit > 100 {
		return nil, fmt.Errorf("invalid corpus count or result limit")
	}
	for i, spec := range m.Corpora {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !identifier.MatchString(spec.ID) || spec.Provider != "chatgpt" || spec.Origin == "" || spec.Space == "" {
			return nil, fmt.Errorf("corpus %d: invalid identity or unsupported provider", i)
		}
		if _, exists := s.Corpora[spec.ID]; exists {
			return nil, fmt.Errorf("duplicate corpus ID")
		}
		payload, err := readBounded(root, spec.Path, maxCorpus)
		if err != nil {
			return nil, fmt.Errorf("corpus %d: %w", i, err)
		}
		if spec.SHA256 != digest(payload) {
			return nil, fmt.Errorf("corpus %d: digest mismatch", i)
		}
		if !json.Valid(payload) {
			return nil, fmt.Errorf("corpus %d: invalid JSON", i)
		}
		s.Corpora[spec.ID] = Corpus{Spec: spec, Data: payload}
	}
	b, err = readBounded(root, m.Cases, maxMetadata)
	if err != nil {
		return nil, fmt.Errorf("cases: %w", err)
	}
	s.CasesSHA256 = digest(b)
	if err := decode(b, &s.Cases); err != nil {
		return nil, fmt.Errorf("cases: %w", err)
	}
	if len(s.Cases) == 0 || len(s.Cases) > 1000 {
		return nil, fmt.Errorf("invalid case count")
	}
	seen, families := map[string]bool{}, map[string]string{}
	for i, c := range s.Cases {
		if err := validateCase(c, s.Corpora); err != nil {
			return nil, fmt.Errorf("case %d: %w", i, err)
		}
		if seen[c.ID] {
			return nil, fmt.Errorf("duplicate case ID")
		}
		seen[c.ID] = true
		if split, ok := families[c.Family]; ok && split != c.Split {
			return nil, fmt.Errorf("family crosses dataset splits")
		}
		families[c.Family] = c.Split
	}
	return s, ctx.Err()
}

func validateCase(c Case, corpora map[string]Corpus) error {
	if !identifier.MatchString(c.ID) || !identifier.MatchString(c.Family) {
		return fmt.Errorf("invalid case identity")
	}
	if c.Split != "dev" && c.Split != "validation" && c.Split != "holdout" {
		return fmt.Errorf("invalid split")
	}
	if _, ok := corpora[c.Corpus]; !ok {
		return fmt.Errorf("unknown corpus")
	}
	for _, id := range []string{c.OtherCorpus, c.RevisedCorpus} {
		if id != "" {
			if _, ok := corpora[id]; !ok {
				return fmt.Errorf("unknown secondary corpus")
			}
		}
	}
	if c.SourceLanguage != "" && c.SourceLanguage != "ru" && c.SourceLanguage != "en" {
		return fmt.Errorf("invalid source language")
	}
	if c.Category != "" {
		switch c.Category {
		case "literal", "cross-language", "morphology", "paraphrase", "negation", "identifiers", "absence":
		default:
			return fmt.Errorf("invalid retrieval category")
		}
	}
	switch c.Kind {
	case "search":
		if c.Query == "" || c.Language == "" || c.NoMatch == (len(c.Supports) != 0) {
			return fmt.Errorf("search requires a query and either supports or no_match")
		}
		for _, set := range c.Supports {
			if len(set) == 0 {
				return fmt.Errorf("empty sufficient support set")
			}
			for _, ref := range set {
				if ref.Conversation == "" || ref.Event == "" {
					return fmt.Errorf("invalid support ref")
				}
				if g := ref.Span; g != nil && (g.Part < 0 || g.Start < 0 || g.End <= g.Start || g.End-g.Start != len(g.Text)) {
					return fmt.Errorf("invalid exact support span")
				}
			}
		}
	case "branch":
		if c.Branch == nil || c.Branch.Conversation == "" || len(c.Branch.Events) == 0 {
			return fmt.Errorf("branch expectations required")
		}
		known := map[string]bool{}
		for _, e := range c.Branch.Events {
			if !identifier.MatchString(e.Event) || known[e.Event] {
				return fmt.Errorf("invalid branch event identity")
			}
			known[e.Event] = true
		}
		for _, e := range c.Branch.Events {
			if e.Parent != "" && (!known[e.Parent] || e.Parent == e.Event) {
				return fmt.Errorf("invalid branch parent")
			}
		}
		if c.Branch.ActiveLeaf != "" && !known[c.Branch.ActiveLeaf] {
			return fmt.Errorf("unknown expected active leaf")
		}
	case "span", "lifecycle":
		q := c.Quote
		if q == nil || q.Source.Conversation == "" || q.Source.Event == "" || q.Source.Locator == "" || q.Part < 0 || q.Start < 0 || q.End <= q.Start || q.End-q.Start != len(q.Text) {
			return fmt.Errorf("invalid independent quote expectation")
		}
		if c.Kind == "lifecycle" && c.Query == "" {
			return fmt.Errorf("lifecycle requires a search precondition")
		}
	case "isolation":
		if c.OtherCorpus == "" || c.Query == "" {
			return fmt.Errorf("isolation requires two corpora and a query")
		}
	default:
		return fmt.Errorf("unsupported case kind")
	}
	return nil
}
