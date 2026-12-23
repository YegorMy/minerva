// Package chatgpt imports the official ChatGPT data export (conversations.json)
// from a frozen snapshot. The export format is unversioned; unknown shapes are
// preserved as raw parts and reported as warnings instead of being guessed.
package chatgpt

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

// Adapter version history (Manifest.Version, part of the import run identity):
//
//	"1" nested audio_transcription parts were stored with empty Part.Text (text only in Raw).
//	"2" nested audio_transcription parts store the transcript string as Part.Text. Re-importing
//	    an export first imported by version 1 creates new revisions for the events that
//	    contain such parts; other events are unchanged.
type Adapter struct{}

func New() source.Adapter   { return &Adapter{} }
func (*Adapter) ID() string { return "chatgpt" }

// relevant matches conversations.json and conversations-<digits>.json.
func relevant(p string) bool {
	name := strings.ToLower(p[strings.LastIndexAny(p, `/\`)+1:])
	if name == "conversations.json" {
		return true
	}
	mid, ok := strings.CutPrefix(name, "conversations-")
	if !ok {
		return false
	}
	mid, ok = strings.CutSuffix(mid, ".json")
	if !ok || mid == "" {
		return false
	}
	for _, c := range mid {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func selectFiles(s source.Snapshot) []source.File {
	var files []source.File
	for _, f := range s.Files {
		if relevant(f.Path) {
			files = append(files, f)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files
}

// guardReader counts bytes, honours cancellation, and rejects a single array
// element that would require buffering more than MaxRecordBytes (plus slack
// for the decoder's read-ahead).
type guardReader struct {
	r      io.Reader
	ctx    context.Context
	read   int64
	mark   int64 // input offset at the end of the previous element
	oversz bool
}

const slack = 1 << 20

func (g *guardReader) Read(p []byte) (int, error) {
	if err := g.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := g.r.Read(p)
	g.read += int64(n)
	if g.read-g.mark > source.MaxRecordBytes+slack {
		g.oversz = true
		return n, fmt.Errorf("oversized element")
	}
	return n, err
}

// elements streams the top-level array of one file.
type elements struct {
	f     *os.File
	g     *guardReader
	dec   *json.Decoder
	path  string
	index int
	begun bool
}

func openElements(ctx context.Context, s source.Snapshot, f source.File) (*elements, error) {
	p, err := s.Path(f)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	g := &guardReader{r: file, ctx: ctx}
	return &elements{f: file, g: g, dec: json.NewDecoder(g), path: f.Path}, nil
}

func (e *elements) fail(ctx context.Context, what string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("chatgpt %s element %d: %s", e.path, e.index, what)
}

// next returns the next array element or io.EOF at the end of the array.
func (e *elements) next(ctx context.Context) (json.RawMessage, int, error) {
	e.g.ctx = ctx
	if !e.begun {
		tok, err := e.dec.Token()
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			return nil, 0, fmt.Errorf("chatgpt %s: not a JSON array of conversations", e.path)
		}
		if d, ok := tok.(json.Delim); !ok || d != '[' {
			return nil, 0, fmt.Errorf("chatgpt %s: top level is not a JSON array", e.path)
		}
		e.begun = true
	}
	if !e.dec.More() {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		if _, err := e.dec.Token(); err != nil {
			return nil, 0, e.fail(ctx, "unterminated array")
		}
		// Only whitespace may follow the array: reject a second document or garbage.
		if _, err := e.dec.Token(); err != io.EOF {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			return nil, 0, fmt.Errorf("chatgpt %s: unexpected data after the top-level array", e.path)
		}
		return nil, 0, io.EOF
	}
	var raw json.RawMessage
	if err := e.dec.Decode(&raw); err != nil {
		if e.g.oversz {
			return nil, 0, e.fail(ctx, "oversized conversation element")
		}
		return nil, 0, e.fail(ctx, "malformed JSON element")
	}
	if len(raw) > source.MaxRecordBytes {
		return nil, 0, e.fail(ctx, "oversized conversation element")
	}
	e.g.mark = e.dec.InputOffset()
	i := e.index
	e.index++
	return raw, i, nil
}

func (e *elements) close() error { return e.f.Close() }

func (*Adapter) Inspect(ctx context.Context, s source.Snapshot) (source.Manifest, error) {
	m := source.Manifest{Adapter: "chatgpt", Version: "2", Warnings: []source.Diagnostic{}}
	files := selectFiles(s)
	progress := source.StartInspection(ctx, files)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		m.Files++
		progress.StartFile(f)
		els, err := openElements(ctx, s, f)
		if err != nil {
			return m, err
		}
		supported, unsupported := 0, 0
		for {
			raw, _, err := els.next(ctx)
			if err == io.EOF {
				break
			}
			if err != nil {
				els.close()
				return m, err
			}
			var c struct {
				Mapping map[string]json.RawMessage `json:"mapping"`
			}
			if json.Unmarshal(raw, &c) == nil && c.Mapping != nil {
				supported++
			} else {
				unsupported++
			}
			progress.Record(els.g.read)
		}
		els.close()
		progress.FinishFile(f)
		if supported > 0 {
			m.Warnings = append(m.Warnings, source.Diagnostic{Code: "schema_supported", File: f.Path, Message: "ChatGPT conversations export schema detected."})
		}
		if unsupported > 0 {
			m.Warnings = append(m.Warnings, source.Diagnostic{Code: "unsupported_schema", File: f.Path, Message: fmt.Sprintf("%d array elements lack a conversation mapping and will be skipped or partially imported.", unsupported)})
		}
	}
	supportedAny := false
	for _, w := range m.Warnings {
		if w.Code == "schema_supported" {
			supportedAny = true
		}
	}
	if !supportedAny {
		return m, fmt.Errorf("no supported ChatGPT conversations found in snapshot")
	}
	return m, nil
}

func (a *Adapter) Open(ctx context.Context, s source.Snapshot, cp source.Checkpoint) (source.Stream, error) {
	if cp.Position != 0 {
		return nil, fmt.Errorf("chatgpt adapter only supports replay from position zero")
	}
	if cp.Snapshot != "" && cp.Snapshot != s.Fingerprint {
		return nil, fmt.Errorf("checkpoint snapshot mismatch")
	}
	files := selectFiles(s)
	if len(files) == 0 {
		return nil, fmt.Errorf("no ChatGPT conversations files in snapshot")
	}
	return &stream{s: s, files: files, fp: s.Fingerprint, seen: map[string]bool{}}, nil
}

type stream struct {
	s      source.Snapshot
	files  []source.File
	idx    int
	els    *elements
	fp     string
	closed bool
	queue  []source.Record
	seen   map[string]bool
}

func (t *stream) Next(ctx context.Context) (source.Record, error) {
	for {
		if err := ctx.Err(); err != nil {
			return source.Record{}, err
		}
		if t.closed {
			return source.Record{}, io.EOF
		}
		if len(t.queue) > 0 {
			r := t.queue[0]
			t.queue[0] = source.Record{}
			t.queue = t.queue[1:]
			return r, nil
		}
		if t.els == nil {
			if t.idx >= len(t.files) {
				return source.Record{}, io.EOF
			}
			els, err := openElements(ctx, t.s, t.files[t.idx])
			if err != nil {
				return source.Record{}, err
			}
			t.els = els
		}
		raw, idx, err := t.els.next(ctx)
		if err == io.EOF {
			t.els.close()
			t.els = nil
			t.idx++
			continue
		}
		if err != nil {
			return source.Record{}, err
		}
		t.queue = t.convert(t.files[t.idx].Path, idx, raw)
	}
}

func (t *stream) Checkpoint() source.Checkpoint { return source.Checkpoint{Snapshot: t.fp} }
func (t *stream) Close() error {
	t.closed = true
	t.queue = nil
	if t.els != nil {
		err := t.els.close()
		t.els = nil
		return err
	}
	return nil
}

type rawNode struct {
	ID       string          `json:"id"`
	Message  json.RawMessage `json:"message"`
	Parent   *string         `json:"parent"`
	Children []string        `json:"children"`
}

type message struct {
	ID     string `json:"id"`
	Author struct {
		Role string `json:"role"`
	} `json:"author"`
	CreateTime json.RawMessage `json:"create_time"`
	Content    json.RawMessage `json:"content"`
}

type nodeInfo struct {
	id      string
	hasMsg  bool
	raw     json.RawMessage
	msg     message
	parent  string
	ctime   float64
	hasTime bool
	depth   int
	key     string
}

func floatTime(raw json.RawMessage) (float64, bool) {
	var f float64
	if len(raw) == 0 || json.Unmarshal(raw, &f) != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, false
	}
	return f, true
}

func str(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// convert turns one conversation element into records. It never puts
// conversation text or titles in diagnostics.
func (t *stream) convert(file string, elem int, raw json.RawMessage) []source.Record {
	var c struct {
		ID             json.RawMessage    `json:"id"`
		ConversationID json.RawMessage    `json:"conversation_id"`
		Title          json.RawMessage    `json:"title"`
		CurrentNode    json.RawMessage    `json:"current_node"`
		Mapping        map[string]rawNode `json:"mapping"`
	}
	loc := fmt.Sprintf("element:%d", elem)
	warn := func(code, locator, msg string) source.Record {
		return source.Record{Warning: &source.Diagnostic{Code: code, File: file, Message: msg}, File: file, Locator: locator}
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return []source.Record{warn("malformed_conversation", loc, "Conversation element has an unexpected shape and was skipped.")}
	}
	key := str(c.ConversationID)
	if key == "" {
		key = str(c.ID)
	}
	if key == "" {
		return []source.Record{warn("missing_conversation_id", loc, "Conversation has neither conversation_id nor id and was skipped.")}
	}
	if t.seen[key] {
		return []source.Record{warn("duplicate_conversation", key, "Conversation key already seen in this snapshot; later copy skipped.")}
	}
	t.seen[key] = true

	out := []source.Record{}
	nodes := make(map[string]*nodeInfo, len(c.Mapping))
	ids := make([]string, 0, len(c.Mapping))
	var late []source.Record
	for nid, n := range c.Mapping {
		ids = append(ids, nid)
		ni := &nodeInfo{id: nid}
		if n.Parent != nil {
			ni.parent = *n.Parent
		}
		if len(n.Message) > 0 && string(n.Message) != "null" {
			var m message
			if err := json.Unmarshal(n.Message, &m); err != nil {
				late = append(late, warn("malformed_message", key+"/"+nid, "Message has an unexpected shape and was skipped."))
			} else {
				ni.hasMsg, ni.raw, ni.msg = true, n.Message, m
				ni.ctime, ni.hasTime = floatTime(m.CreateTime)
			}
		}
		nodes[nid] = ni
	}
	sort.Strings(ids)
	sort.Slice(late, func(i, j int) bool { return late[i].Locator < late[j].Locator })

	// nearest message ancestor and message depth, memoised, cycle-safe.
	type up struct {
		anc   string
		depth int
	}
	memo := map[string]up{}
	busy := map[string]bool{}
	cycle := false
	var walk func(id string) up
	walk = func(id string) up {
		if u, ok := memo[id]; ok {
			return u
		}
		n := nodes[id]
		if n == nil || n.parent == "" || nodes[n.parent] == nil {
			memo[id] = up{}
			return up{}
		}
		if busy[id] {
			cycle = true
			return up{}
		}
		busy[id] = true
		pu := walk(n.parent)
		busy[id] = false
		var u up
		if nodes[n.parent].hasMsg {
			u = up{anc: n.parent, depth: pu.depth + 1}
		} else {
			u = pu
		}
		memo[id] = u
		return u
	}
	var msgs []*nodeInfo
	for _, id := range ids {
		n := nodes[id]
		u := walk(id)
		if n.hasMsg {
			n.depth = u.depth
			msgs = append(msgs, n)
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool {
		a, b := msgs[i], msgs[j]
		if a.depth != b.depth {
			return a.depth < b.depth
		}
		if a.hasTime != b.hasTime {
			return a.hasTime
		}
		if a.hasTime && a.ctime != b.ctime {
			return a.ctime < b.ctime
		}
		if a.msg.ID != b.msg.ID {
			return a.msg.ID < b.msg.ID
		}
		return a.id < b.id
	})

	// Event keys: message id, falling back to the node id; collisions fall back too.
	used := map[string]bool{}
	var keyWarn []source.Record
	for _, n := range msgs {
		k := n.msg.ID
		if k == "" || used[k] {
			if k != "" {
				keyWarn = append(keyWarn, warn("duplicate_message_id", key+"/"+n.id, "Message id repeats within the conversation; node id used as event key."))
			}
			k = n.id
		}
		for used[k] {
			k += "~"
		}
		used[k] = true
		n.key = k
	}

	// Active leaf.
	active := ""
	if cur := str(c.CurrentNode); cur != "" && nodes[cur] != nil {
		if nodes[cur].hasMsg {
			active = nodes[cur].key
		} else if a := walk(cur).anc; a != "" {
			active = nodes[a].key
		}
	}
	title := str(c.Title)
	out = append(out, source.Record{Conversation: &source.Conversation{Key: key, Title: title, ActiveLeafKey: active}, File: file, Locator: key})
	if active == "" {
		out = append(out, warn("active_leaf_unknown", key, "Selected branch (current_node) is absent or unresolvable; active leaf left unset."))
	}
	if cycle {
		out = append(out, warn("mapping_cycle", key, "Conversation mapping contains a parent cycle; ancestry was truncated."))
	}
	out = append(out, late...)
	out = append(out, keyWarn...)

	for i, n := range msgs {
		parentKey := ""
		if a := walk(n.id).anc; a != "" {
			parentKey = nodes[a].key
		}
		loc := key + "/" + n.id
		parts, supported := buildParts(n.msg.Content)
		ct := contentType(n.msg.Content)
		if !supported {
			out = append(out, warn("unsupported_content", loc, "Message content shape is not understood; raw content preserved."))
		}
		var at *time.Time
		if n.hasTime {
			sec := math.Floor(n.ctime)
			us := math.Round((n.ctime - sec) * 1e6)
			tm := time.Unix(int64(sec), int64(us)*1000).UTC()
			at = &tm
		}
		out = append(out, source.Record{Event: &source.Event{
			Key: n.key, ConversationKey: key, ParentKey: parentKey, Ordinal: int64(i + 1),
			Role: n.msg.Author.Role, Kind: ct, OccurredAt: at, SourceTime: source.RecordTime(at), Parts: parts,
			Raw: append(json.RawMessage(nil), n.raw...),
		}, File: file, Locator: loc})
	}
	return out
}

func contentType(content json.RawMessage) string {
	var x map[string]json.RawMessage
	if json.Unmarshal(content, &x) != nil {
		return ""
	}
	return str(x["content_type"])
}

func buildParts(content json.RawMessage) ([]model.Part, bool) {
	parts := []model.Part{}
	var x map[string]json.RawMessage
	if len(content) == 0 || json.Unmarshal(content, &x) != nil || x == nil {
		if len(content) > 0 && string(content) != "null" {
			parts = append(parts, model.Part{Kind: "unknown", Raw: append(json.RawMessage(nil), content...)})
		}
		return parts, false
	}
	ct := str(x["content_type"])
	if p, ok := x["parts"]; ok {
		var items []json.RawMessage
		if json.Unmarshal(p, &items) == nil {
			for _, it := range items {
				var s string
				if json.Unmarshal(it, &s) == nil {
					parts = append(parts, model.Part{Kind: "text", Text: s})
					continue
				}
				var o map[string]json.RawMessage
				if json.Unmarshal(it, &o) == nil && o != nil {
					k := str(o["content_type"])
					if k == "" {
						k = "object"
					}
					// Version 2: a nested audio transcript is canonical text (Part.Text), so
					// SpanRefs address it like any other text; the part kind stays.
					if k == "audio_transcription" {
						var tr string
						if json.Unmarshal(o["text"], &tr) == nil && o["text"] != nil {
							parts = append(parts, model.Part{Kind: k, Text: tr, Raw: append(json.RawMessage(nil), it...)})
							continue
						}
					}
					parts = append(parts, model.Part{Kind: k, Raw: append(json.RawMessage(nil), it...)})
					continue
				}
				parts = append(parts, model.Part{Kind: "value", Raw: append(json.RawMessage(nil), it...)})
			}
			return parts, true
		}
	} else if tx, ok := x["text"]; ok {
		var s string
		if json.Unmarshal(tx, &s) == nil {
			return append(parts, model.Part{Kind: "text", Text: s}), true
		}
	}
	if ct == "" {
		ct = "unknown"
	}
	return append(parts, model.Part{Kind: ct, Raw: append(json.RawMessage(nil), content...)}), false
}
