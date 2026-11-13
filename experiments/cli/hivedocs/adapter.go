package hivedocs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/source"
)

// hiveAdapter turns the selected documents into one conversation each, with one
// "document" event per markdown heading section. Snapshot paths are the absolute
// file paths without the leading slash (snapshot root is "/").
type hiveAdapter struct{ docs map[string]*docInfo }

func newAdapter(docs []*docInfo) *hiveAdapter {
	a := &hiveAdapter{docs: map[string]*docInfo{}}
	for _, d := range docs {
		a.docs[snapPath(d.Abs)] = d
	}
	return a
}

func snapPath(abs string) string { return strings.TrimPrefix(filepath.ToSlash(abs), "/") }

func (*hiveAdapter) ID() string { return "hivedocs" }

func (a *hiveAdapter) Inspect(context.Context, source.Snapshot) (source.Manifest, error) {
	return source.Manifest{Adapter: "hivedocs", Version: "2", Files: len(a.docs), TextCoverage: &model.TextCoverage{}}, nil
}

func (a *hiveAdapter) Open(ctx context.Context, s source.Snapshot, cp source.Checkpoint) (source.Stream, error) {
	if cp.Position != 0 {
		return nil, fmt.Errorf("hivedocs replays from position zero only")
	}
	var recs []source.Record
	for _, f := range s.Files {
		d := a.docs[f.Path]
		if d == nil {
			continue
		}
		p, err := s.Path(f)
		if err != nil {
			return nil, err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		recs = append(recs, docRecords(d, f.Path, string(b))...)
	}
	return &source.SliceStream{Records: recs, Fingerprint: s.Fingerprint}, nil
}

type eventRaw struct {
	Path       string `json:"path"`
	Root       string `json:"root"`
	Rel        string `json:"rel"`
	Class      string `json:"class"`
	Heading    string `json:"heading_path"`
	ByteStart  int    `json:"byte_start"`
	ByteEnd    int    `json:"byte_end"`
	DateSource string `json:"date_source"`
	DatePrec   string `json:"date_precision,omitempty"`
	Date       string `json:"date,omitempty"`
	// Hints: signed metadata, never the event time. The write-index first/last write cover any
	// write-like event (Edit, patch too); the mtime does not prove when the bytes were authored.
	HintFirstWrite string `json:"hint_first_write,omitempty"`
	HintLastWrite  string `json:"hint_last_write,omitempty"`
	HintFileMtime  string `json:"hint_file_mtime,omitempty"`
	// Candidates are honest upper bounds on the write time (file_mtime, git_commit) and Chosen the
	// not_after bound taken from them; a bound is never authored_at.
	Candidates     []timeCandidate   `json:"time_candidates,omitempty"`
	Chosen         *timeCandidate    `json:"time_chosen,omitempty"`
	NoneReason     string            `json:"no_time_reason,omitempty"`
	WriteUnmatched bool              `json:"write_events_unmatched,omitempty"`
	Session        string            `json:"session,omitempty"`
	Frontmatter    map[string]string `json:"frontmatter,omitempty"`
}

func docRecords(d *docInfo, file, text string) []source.Record {
	title := d.FM["title"]
	if title == "" {
		title = d.Rel
	}
	ws := source.WorkspaceOf(filepath.Dir(d.Abs))
	if ws != nil && ws.RepoRoot == "" { // project = the directory holding .hive-workspace
		proj := filepath.Dir(d.Root)
		ws.RepoRoot, ws.Repo = proj, filepath.Base(proj)
		if rel, err := filepath.Rel(proj, ws.CWD); err == nil && rel != "." {
			ws.RelPath = filepath.ToSlash(rel)
		}
	}
	secs := sections(text, strings.HasSuffix(strings.ToLower(d.Rel), ".md"))
	leaf := ""
	if len(secs) > 0 {
		leaf = fmt.Sprintf("s%04d", len(secs)-1)
	}
	recs := []source.Record{{Conversation: &source.Conversation{Key: d.Abs, Title: title, Workspace: ws, ActiveLeafKey: leaf}, File: file, Locator: "document"}}
	meta := map[string]string{}
	for _, k := range ticketFields {
		if v, ok := d.FM[k]; ok {
			meta[k] = v
		}
	}
	base := eventRaw{Path: d.Abs, Root: d.Root, Rel: d.Rel, Class: d.Class, DateSource: d.DateSource, Session: d.Session, Frontmatter: meta,
		HintFirstWrite: d.HintFirstWrite, HintLastWrite: d.HintLastWrite, WriteUnmatched: d.WriteUnmatched, Candidates: d.Cands, Chosen: d.Chosen, NoneReason: d.NoneReason,
		HintFileMtime: d.Mtime.Format("2006-01-02T15:04:05.000000000Z")}
	// All sections are slices of the same bytes, so they share the document's source time.
	var st *model.SourceTime
	switch d.DateSource {
	case "write_event_exact":
		base.DatePrec, base.Date = model.SourceTimeInstant, d.Occurred.Format(time.RFC3339Nano)
		st = model.InstantSourceTime(*d.Occurred, "write_event")
	case "not_after_file_mtime", "not_after_git_commit":
		base.DatePrec, base.Date = model.SourceTimeNotAfter, d.Chosen.At
		st = &model.SourceTime{At: d.Chosen.At, Precision: model.SourceTimeNotAfter, Source: d.Chosen.Source}
	case "frontmatter_day":
		base.DatePrec, base.Date = model.SourceTimeDay, d.Day
		st = &model.SourceTime{At: d.Day, Precision: model.SourceTimeDay, Source: "frontmatter_created"}
	}
	for i, sec := range secs {
		raw := base
		raw.Heading, raw.ByteStart, raw.ByteEnd = sec.path, sec.start, sec.end
		rb, _ := json.Marshal(raw)
		parent := ""
		if i > 0 {
			parent = fmt.Sprintf("s%04d", i-1)
		}
		recs = append(recs, source.Record{File: file, Locator: fmt.Sprintf("%d-%d:%s", sec.start, sec.end, sec.path), Event: &source.Event{
			Key: fmt.Sprintf("s%04d", i), ConversationKey: d.Abs, ParentKey: parent, Ordinal: int64(i), Role: "other", Kind: "document",
			OccurredAt: d.Occurred, SourceTime: st, Parts: []model.Part{{Kind: "text", Text: text[sec.start:sec.end]}}, Raw: rb,
		}})
	}
	return recs
}

type section struct {
	path       string
	start, end int
}

var headingRe = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?[ \t]*$`)
var fenceRe = regexp.MustCompile("^ {0,3}(```|~~~)")

// sections splits on markdown headings outside code fences and frontmatter.
// Section texts are exact, contiguous substrings that tile the whole file;
// content before the first heading (incl. frontmatter) is its own first section.
// Non-markdown files are one section.
func sections(text string, markdown bool) []section {
	if !markdown {
		return []section{{"", 0, len(text)}}
	}
	_, pos := frontmatter(text)
	type cut struct {
		at    int
		level int
		title string
	}
	var cuts []cut
	fence := ""
	for pos < len(text) {
		end := strings.IndexByte(text[pos:], '\n')
		next := len(text)
		line := text[pos:]
		if end >= 0 {
			next, line = pos+end+1, text[pos:pos+end]
		}
		line = strings.TrimRight(line, "\r")
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			if fence == "" {
				fence = m[1]
			} else if fence == m[1] {
				fence = ""
			}
		} else if fence == "" {
			if m := headingRe.FindStringSubmatch(line); m != nil {
				cuts = append(cuts, cut{pos, len(m[1]), strings.TrimRight(strings.TrimSpace(m[2]), "# ")})
			}
		}
		pos = next
	}
	var out []section
	first := 0
	if len(cuts) > 0 {
		first = cuts[0].at
	} else {
		first = len(text)
	}
	if strings.TrimSpace(text[:first]) != "" {
		out = append(out, section{"", 0, first})
	} else if len(cuts) > 0 {
		cuts[0].at = 0 // leading whitespace stays inside the first heading section
	}
	var stack []cut
	for i, c := range cuts {
		for len(stack) > 0 && stack[len(stack)-1].level >= c.level {
			stack = stack[:len(stack)-1]
		}
		stack = append(stack, c)
		end := len(text)
		if i+1 < len(cuts) {
			end = cuts[i+1].at
		}
		titles := make([]string, len(stack))
		for j, s := range stack {
			titles[j] = s.title
		}
		out = append(out, section{strings.Join(titles, " > "), c.at, end})
	}
	if len(out) == 0 {
		out = []section{{"", 0, len(text)}}
	}
	return out
}
