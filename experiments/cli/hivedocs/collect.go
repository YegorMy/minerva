package hivedocs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const maxDocBytes = 8 << 20

// Directories that never hold agent-authored documents. Hidden directories
// (.git, .review-worktree, .outer-review-artifacts, .capability-cache, nested
// .hive-workspace, .hive-worktrees, .claude/worktrees) are skipped as a class.
var junkDirs = map[string]bool{
	"node_modules": true, "target": true, "dist": true, "build": true, "__pycache__": true,
	"venv": true, "coverage": true, "cache": true, "out": true, "tmp": true, "logs": true,
	"ticket-stores": true, "private": true, "store": true, "store-b": true, "blobs": true,
	"inline_contracts": true,
}

var manifests = []string{".git", "package.json", "Cargo.toml", "go.mod", "pyproject.toml", "requirements.txt"}

var secretWords = []string{"secret", "token", "credential", "auth"}

var featurePrefixes = []string{"PRD", "BRIEF", "PLAN", "RESEARCH", "DECISION", "REVIEW", "CONVERGENCE", "SUMMARY", "BOARD",
	"TICKET", "DECOMPOSITION", "BRAINSTORM", "WAVE", "SWARM", "CONTRACT_PROPOSAL", "HANDOFF", "NOTES", "FINDINGS", "VERIFY"}

var featureDirs = map[string]bool{"waves": true, "swarm": true, "brainstorm": true, "brainstorms": true, "briefs": true,
	"reviews": true, "research": true, "decisions": true, "plans": true, "prd": true, "tickets": true, "board": true,
	"verification": true, "contract_proposals": true, "decomposition": true}

var classDirs = map[string]string{"tickets": "tickets", "features": "features", "brainstorm": "brainstorm", "brainstorms": "brainstorm",
	"swarm": "swarm", "reviews": "reviews", "notes": "notes", "research": "research"}

var dayRe = regexp.MustCompile(`^\s*["']?(\d{4}-\d{2}-\d{2})`)

// ticketFields are copied from frontmatter into every event's raw JSON.
var ticketFields = []string{"id", "title", "status", "priority", "ticket_type", "created", "updated", "depends_on",
	"parent_ticket", "feature_id", "assigned_project"}

// writeEntry is one path of the write index (see write_index.py). FirstWrite/LastWrite cover every
// write-like event and are hints only; WriteSHAs maps the sha256 of a full-content Write to its
// latest timestamp and is the only part that can prove when the current bytes were written.
type writeEntry struct {
	FirstWrite string            `json:"first_write"`
	LastWrite  string            `json:"last_write,omitempty"`
	Session    string            `json:"session"`
	WriteSHAs  map[string]string `json:"write_shas,omitempty"`
}

type docInfo struct {
	Abs, Root, Rel, Class, SHA string
	Size                       int64
	Mtime                      time.Time
	FM                         map[string]string
	DateSource                 string // write_event_exact | frontmatter_day | not_after_file_mtime | not_after_git_commit | none
	Day                        string // frontmatter_day: YYYY-MM-DD
	Occurred                   *time.Time
	Session                    string
	// Hints, never a source time: write-index first/last write of any kind (the file mtime is Mtime).
	HintFirstWrite, HintLastWrite string
	WriteUnmatched                bool // write events exist for the path but none wrote the current bytes
	Cands                         []timeCandidate
	Chosen                        *timeCandidate // the not_after bound taken from Cands
	NoneReason                    string
}

type counts struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

type rootStats struct {
	counts
	ByClass     map[string]*counts `json:"by_class"`
	DateSources map[string]int     `json:"date_sources"`
	// WriteEventsUnmatched counts docs that have write events, none of which wrote the current bytes.
	WriteEventsUnmatched int `json:"write_events_unmatched"`
	// NoneReasons counts documents without any time, by reason.
	NoneReasons map[string]int `json:"none_reasons"`
}

type summary struct {
	Roots       map[string]*rootStats `json:"roots"`
	Total       rootStats             `json:"total"`
	Duplicates  counts                `json:"duplicates"`
	Skipped     map[string]int        `json:"skipped"`
	EventsTotal int                   `json:"events,omitempty"`
}

func newStats() *rootStats {
	return &rootStats{ByClass: map[string]*counts{}, DateSources: map[string]int{}, NoneReasons: map[string]int{}}
}

func (r *rootStats) add(d *docInfo) {
	r.Files++
	r.Bytes += d.Size
	c := r.ByClass[d.Class]
	if c == nil {
		c = &counts{}
		r.ByClass[d.Class] = c
	}
	c.Files++
	c.Bytes += d.Size
	r.DateSources[d.DateSource]++
	if d.WriteUnmatched {
		r.WriteEventsUnmatched++
	}
	if d.NoneReason != "" {
		r.NoneReasons[d.NoneReason]++
	}
}

func readRoots(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read roots file")
	}
	var roots []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if !filepath.IsAbs(l) {
			return nil, errors.New("roots must be absolute paths")
		}
		if st, err := os.Stat(l); err != nil || !st.IsDir() {
			return nil, errors.New("a root is not a directory")
		}
		roots = append(roots, filepath.Clean(l))
	}
	if len(roots) == 0 {
		return nil, errors.New("roots file lists no roots")
	}
	return roots, nil
}

// readExcludes reads --exclude: one absolute directory per line (# comments ok).
func readExcludes(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read exclude file")
	}
	var dirs []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if !filepath.IsAbs(l) {
			return nil, errors.New("exclude paths must be absolute")
		}
		dirs = append(dirs, filepath.Clean(l))
	}
	return dirs, nil
}

// excluded reports whether p lies under one of dirs (directory boundary, not string prefix).
func excluded(p string, dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(p, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func readIndex(path string) (map[string]writeEntry, error) {
	idx := map[string]writeEntry{}
	if path == "" {
		return idx, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read write index")
	}
	if json.Unmarshal(b, &idx) != nil {
		return nil, errors.New("write index is not a JSON object of {path: {first_write, session}}")
	}
	return idx, nil
}

// mechanical reports project mechanical families: review-context-*.md, *.epoch-*
// archive copies and receipt directories (names ending in "receipts").
func mechanical(rel string) bool {
	parts := strings.Split(strings.ToLower(rel), "/")
	for _, p := range parts[:len(parts)-1] {
		if strings.HasSuffix(p, "receipts") {
			return true
		}
	}
	base := parts[len(parts)-1]
	return strings.HasPrefix(base, "review-context-") || strings.Contains(base, ".epoch-")
}

func secretLike(rel string) bool {
	for _, p := range strings.Split(strings.ToLower(rel), "/") {
		if strings.HasPrefix(p, "owner-notes") || strings.HasSuffix(p, ".env") || p == "env.sh" {
			return true
		}
		for _, w := range secretWords {
			if strings.Contains(p, w) {
				return true
			}
		}
	}
	return false
}

// featureDoc keeps only agent-document-looking files below features/<name>/.
func featureDoc(rel string) bool {
	parts := strings.Split(rel, "/") // features, <name>, ...
	if len(parts) < 3 {
		return false
	}
	name := strings.ToUpper(parts[len(parts)-1])
	for _, p := range featurePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	if strings.Contains(strings.ReplaceAll(name, "-", "_"), "CONTRACT_PROPOSAL") {
		return true
	}
	dirs := parts[2 : len(parts)-1]
	for i, d := range dirs {
		if i < 3 && featureDirs[strings.ToLower(d)] {
			return true
		}
	}
	return false
}

func classOf(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) == 1 {
		return "root"
	}
	if c, ok := classDirs[strings.ToLower(parts[0])]; ok {
		return c
	}
	return "other"
}

func isRepoDir(dir string) bool {
	for _, m := range manifests {
		if _, err := os.Lstat(filepath.Join(dir, m)); err == nil {
			return true
		}
	}
	return false
}

// collect walks the roots and returns selected, deduplicated documents.
func collect(roots, excludes []string, idx map[string]writeEntry) ([]*docInfo, *summary, error) {
	sum := &summary{Roots: map[string]*rootStats{}, Total: *newStats(), Skipped: map[string]int{}}
	seen := map[string]bool{}
	gl := newGitLookup()
	var docs []*docInfo
	for _, root := range roots {
		rs := newStats()
		sum.Roots[root] = rs
		err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return errors.New("cannot enumerate a root")
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			name := e.Name()
			if e.Type()&fs.ModeSymlink != 0 {
				sum.Skipped["symlink"]++
				return nil
			}
			if e.IsDir() {
				switch {
				case rel == ".":
					return nil
				case strings.HasPrefix(name, "."):
					sum.Skipped["hidden_dir"]++
					return filepath.SkipDir
				case junkDirs[strings.ToLower(name)]:
					sum.Skipped["junk_dir"]++
					return filepath.SkipDir
				case isRepoDir(p):
					sum.Skipped["repo_subtree"]++
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(name))
			if ext != ".md" && ext != ".yaml" && ext != ".yml" {
				return nil
			}
			switch {
			case excluded(p, excludes):
				sum.Skipped["excluded"]++
				return nil
			case secretLike(rel):
				sum.Skipped["secret_like_name"]++
				return nil
			case mechanical(rel):
				sum.Skipped["mechanical"]++
				return nil
			case strings.HasPrefix(rel, "features/") && !featureDoc(rel):
				sum.Skipped["features_non_doc"]++
				return nil
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			if info.Size() == 0 || info.Size() > maxDocBytes {
				sum.Skipped["empty_or_too_large"]++
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				sum.Skipped["unreadable"]++
				return nil
			}
			if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
				sum.Skipped["binary_or_non_utf8"]++
				return nil
			}
			h := sha256.Sum256(data)
			d := &docInfo{Abs: p, Root: root, Rel: rel, Class: classOf(rel), SHA: hex.EncodeToString(h[:]),
				Size: info.Size(), Mtime: info.ModTime().UTC()}
			if seen[d.SHA] {
				sum.Duplicates.Files++
				sum.Duplicates.Bytes += d.Size
				return nil
			}
			seen[d.SHA] = true
			if ext == ".md" {
				d.FM, _ = frontmatter(string(data))
			}
			assignDate(d, data, idx, gl)
			docs = append(docs, d)
			rs.add(d)
			sum.Total.add(d)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	sort.SliceStable(docs, func(i, j int) bool { return docs[i].Abs < docs[j].Abs })
	return docs, sum, nil
}

// timeCandidate is one honest upper bound on when the current bytes were written.
type timeCandidate struct {
	Source string `json:"source"` // file_mtime | git_commit
	At     string `json:"at"`
	Commit string `json:"commit,omitempty"`
	Blob   string `json:"blob,omitempty"`
}

func boundAt(d *docInfo) string {
	if d.Chosen == nil {
		return ""
	}
	return d.Chosen.Source + d.Chosen.At
}

// assignDate decides the time of the document bytes, first match wins:
//  1. write_event_exact: a Claude Write event whose content sha256 equals the current bytes; the
//     LATEST such event is an instant (source write_event).
//  2. frontmatter_day: frontmatter "created" day (source frontmatter_created).
//  3. not_after_<source>: the earliest of the candidates, a bound only, never an event time:
//     file_mtime, and git_commit (committer date of the earliest commit holding exactly these bytes
//     at this path).
//  4. none (reason no_time_source): no source time; the document is still imported.
//
// The first/last write of any kind in the index only proves the path existed or was touched; they
// stay hints in raw.
func assignDate(d *docInfo, data []byte, idx map[string]writeEntry, g *gitLookup) {
	if w, ok := idx[d.Abs]; ok {
		d.HintFirstWrite, d.HintLastWrite, d.Session = w.FirstWrite, w.LastWrite, w.Session
		if at, ok := w.WriteSHAs[d.SHA]; ok {
			if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
				t = t.UTC()
				d.Occurred, d.DateSource = &t, "write_event_exact"
				return
			}
		}
		d.WriteUnmatched = true
	}
	if m := dayRe.FindStringSubmatch(d.FM["created"]); m != nil {
		if _, err := time.Parse("2006-01-02", m[1]); err == nil {
			d.Day, d.DateSource = m[1], "frontmatter_day"
			return
		}
	}
	if !d.Mtime.IsZero() {
		d.Cands = append(d.Cands, timeCandidate{Source: "file_mtime", At: d.Mtime.UTC().Format(time.RFC3339Nano)})
	}
	if c, ok := g.exactBlob(d, data); ok {
		d.Cands = append(d.Cands, c)
	}
	for i := range d.Cands {
		// earliest wins; on a tie the later-listed git_commit wins
		if d.Chosen == nil || !mustTime(d.Cands[i].At).After(mustTime(d.Chosen.At)) {
			d.Chosen = &d.Cands[i]
		}
	}
	if d.Chosen == nil {
		d.DateSource, d.NoneReason = "none", "no_time_source"
		return
	}
	d.DateSource = "not_after_" + d.Chosen.Source
}

// frontmatter returns the flat "key: value" lines of a leading --- block and the
// byte offset just after the closing --- line (0 when there is none). Nested or
// multi-line YAML values are not parsed; the raw block stays in the first section.
func frontmatter(text string) (map[string]string, int) {
	if !strings.HasPrefix(text, "---\n") && !strings.HasPrefix(text, "---\r\n") {
		return nil, 0
	}
	fm := map[string]string{}
	pos := strings.Index(text, "\n") + 1
	for n := 0; pos < len(text) && n < 200; n++ {
		end := strings.Index(text[pos:], "\n")
		line := text[pos:]
		next := len(text)
		if end >= 0 {
			line, next = text[pos:pos+end], pos+end+1
		}
		if strings.TrimRight(line, "\r ") == "---" {
			return fm, next
		}
		if k, v, ok := strings.Cut(line, ":"); ok && k != "" && !strings.ContainsAny(k, " \t-#") {
			fm[strings.ToLower(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
		pos = next
	}
	return nil, 0
}
