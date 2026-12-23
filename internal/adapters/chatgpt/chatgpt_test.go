package chatgpt

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/source"
)

func snap(t *testing.T, files map[string]string) source.Snapshot {
	t.Helper()
	root := t.TempDir()
	var fs []source.File
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		fs = append(fs, source.File{Path: name, Size: int64(len(data))})
	}
	return source.Snapshot{Root: root, Files: fs, Fingerprint: "fp"}
}

func collect(t *testing.T, s source.Snapshot) []source.Record {
	t.Helper()
	st, err := New().Open(context.Background(), s, source.Checkpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var out []source.Record
	for {
		r, err := st.Next(context.Background())
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
}

func msg(id, role string, ct any, content string) string {
	b, _ := json.Marshal(id)
	r, _ := json.Marshal(role)
	cts := "null"
	if ct != nil {
		x, _ := json.Marshal(ct)
		cts = string(x)
	}
	if cts == "null" {
		return `{"id":` + string(b) + `,"author":{"role":` + string(r) + `},"content":` + content + `}`
	}
	return `{"id":` + string(b) + `,"author":{"role":` + string(r) + `},"create_time":` + cts + `,"content":` + content + `}`
}

func text(s string) string {
	b, _ := json.Marshal(s)
	return `{"content_type":"text","parts":[` + string(b) + `]}`
}

func node(id string, parent string, children []string, message string) string {
	p := "null"
	if parent != "" {
		p = `"` + parent + `"`
	}
	m := "null"
	if message != "" {
		m = message
	}
	cs, _ := json.Marshal(children)
	return `"` + id + `":{"id":"` + id + `","message":` + m + `,"parent":` + p + `,"children":` + string(cs) + `}`
}

func branching(current string) string {
	return `{"id":"c1","title":"T","create_time":1.5,"current_node":` + current + `,"mapping":{` + strings.Join([]string{
		node("root", "", []string{"n1"}, ""),
		node("n1", "root", []string{"n2a", "n2b"}, msg("m1", "user", 10.0, text("hi"))),
		node("n2a", "n1", nil, msg("m2a", "assistant", 11.0, text("answer A"))),
		node("n2b", "n1", []string{"n3"}, msg("m2b", "assistant", 12.0, text("answer B"))),
		node("n3", "n2b", nil, msg("m3", "user", 13.0, text("thanks"))),
	}, ",") + `}}`
}

func kinds(rs []source.Record) (convs []*source.Conversation, evs []*source.Event, ws []*source.Diagnostic) {
	for _, r := range rs {
		if (r.Conversation != nil) == (r.Event != nil) && r.Warning == nil {
			panic("record must carry exactly one payload")
		}
		if r.File == "" || r.Locator == "" {
			panic("missing file/locator")
		}
		switch {
		case r.Conversation != nil:
			convs = append(convs, r.Conversation)
		case r.Event != nil:
			evs = append(evs, r.Event)
		default:
			ws = append(ws, r.Warning)
		}
	}
	return
}

func TestBranching(t *testing.T) {
	s := snap(t, map[string]string{"conversations.json": "[" + branching(`"n3"`) + "]"})
	rs := collect(t, s)
	convs, evs, ws := kinds(rs)
	if len(convs) != 1 || convs[0].Key != "c1" || convs[0].ActiveLeafKey != "m3" || convs[0].Title != "T" || len(ws) != 0 {
		t.Fatalf("%+v %v", convs, ws)
	}
	if len(evs) != 4 {
		t.Fatalf("events %d", len(evs))
	}
	by := map[string]*source.Event{}
	for _, e := range evs {
		by[e.Key] = e
	}
	if by["m1"].ParentKey != "" || by["m2a"].ParentKey != "m1" || by["m2b"].ParentKey != "m1" || by["m3"].ParentKey != "m2b" {
		t.Fatalf("parents wrong")
	}
	want := []string{"m1", "m2a", "m2b", "m3"}
	for i, e := range evs {
		if e.Key != want[i] || e.Ordinal != int64(i+1) {
			t.Fatalf("order %d: %s %d", i, e.Key, e.Ordinal)
		}
	}
	if rs[1].Event == nil || rs[1].Locator != "c1/n1" || rs[0].Locator != "c1" || rs[0].File != "conversations.json" {
		t.Fatalf("locators: %q", rs[1].Locator)
	}
	if by["m1"].Role != "user" || by["m1"].Kind != "text" || by["m1"].OccurredAt == nil || by["m1"].OccurredAt.Unix() != 10 {
		t.Fatalf("fields: %+v", by["m1"])
	}
	if st := by["m1"].SourceTime; st == nil || st.Precision != "instant" || st.Source != "source_record" || st.At != "1970-01-01T00:00:10Z" {
		t.Fatalf("source time: %+v", st)
	}
}

func TestActiveLeafNearestAncestorAndUnknown(t *testing.T) {
	// current_node pointing at a null-message node resolves to nearest ancestor with a message.
	doc := `{"conversation_id":"c2","current_node":"tail","mapping":{` + strings.Join([]string{
		node("root", "", []string{"a"}, ""),
		node("a", "root", []string{"tail"}, msg("ma", "user", 1.0, text("x"))),
		node("tail", "a", nil, ""),
	}, ",") + `}}`
	convs, _, ws := kinds(collect(t, snap(t, map[string]string{"conversations.json": "[" + doc + "]"})))
	if convs[0].ActiveLeafKey != "ma" || len(ws) != 0 {
		t.Fatalf("%+v %v", convs[0], ws)
	}
	for _, cur := range []string{`null`, `"ghost"`} {
		convs, _, ws = kinds(collect(t, snap(t, map[string]string{"conversations.json": "[" + branching(cur) + "]"})))
		if convs[0].ActiveLeafKey != "" || len(ws) != 1 || ws[0].Code != "active_leaf_unknown" {
			t.Fatalf("%s: %+v %v", cur, convs[0], ws)
		}
	}
	// absent key entirely
	doc = strings.Replace(branching("1"), `"current_node":1,`, "", 1)
	convs, _, ws = kinds(collect(t, snap(t, map[string]string{"conversations.json": "[" + doc + "]"})))
	if convs[0].ActiveLeafKey != "" || len(ws) != 1 || ws[0].Code != "active_leaf_unknown" {
		t.Fatalf("absent: %v", ws)
	}
}

func TestNullRootSkippedAndMissingTime(t *testing.T) {
	_, evs, _ := kinds(collect(t, snap(t, map[string]string{"conversations.json": "[" + branching(`"n3"`) + "]"})))
	if evs[0].Key != "m1" || evs[0].ParentKey != "" {
		t.Fatalf("%+v", evs[0])
	}
	doc := `{"id":"c3","mapping":{` + node("a", "", nil, msg("ma", "user", nil, text("x"))) + `}}`
	_, evs, _ = kinds(collect(t, snap(t, map[string]string{"conversations.json": "[" + doc + "]"})))
	if evs[0].OccurredAt != nil || evs[0].SourceTime != nil {
		t.Fatal("fabricated time")
	}
}

func TestContentShapes(t *testing.T) {
	multi := `{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://x"},"caption"]}`
	code := `{"content_type":"code","language":"go","text":"fmt.Println()"}`
	unk := `{"content_type":"thoughts","thoughts":[{"summary":"s"}]}`
	doc := `{"id":"c4","current_node":"c","mapping":{` + strings.Join([]string{
		node("a", "", []string{"b"}, msg("ma", "user", 1.0, multi)),
		node("b", "a", []string{"c"}, msg("mb", "assistant", 2.0, code)),
		node("c", "b", nil, msg("mc", "assistant", 3.0, unk)),
	}, ",") + `}}`
	rs := collect(t, snap(t, map[string]string{"conversations.json": "[" + doc + "]"}))
	_, evs, ws := kinds(rs)
	p := evs[0].Parts
	if len(p) != 2 || p[0].Kind != "image_asset_pointer" || !strings.Contains(string(p[0].Raw), "file-service://x") || p[0].Text != "" || p[1].Kind != "text" || p[1].Text != "caption" {
		t.Fatalf("multimodal: %+v", p)
	}
	if len(evs[1].Parts) != 1 || evs[1].Parts[0].Text != "fmt.Println()" || evs[1].Kind != "code" {
		t.Fatalf("code: %+v", evs[1].Parts)
	}
	if len(evs[2].Parts) != 1 || evs[2].Parts[0].Kind != "thoughts" || len(evs[2].Parts[0].Raw) == 0 {
		t.Fatalf("unknown: %+v", evs[2].Parts)
	}
	if len(ws) != 1 || ws[0].Code != "unsupported_content" || strings.Contains(ws[0].Message, "summary") {
		t.Fatalf("warnings: %+v %+v", ws[0], ws[1])
	}
	// warning is addressed to the offending node.
	for _, r := range rs {
		if r.Warning != nil && (r.Locator != "c4/c" || r.File != "conversations.json") {
			t.Fatalf("warning locator %q", r.Locator)
		}
	}
	// Raw is the message JSON exactly as in the file.
	if string(evs[1].Raw) != msg("mb", "assistant", 2.0, code) {
		t.Fatalf("raw: %s", evs[1].Raw)
	}
}

func TestTextPreservedExactly(t *testing.T) {
	const want = "Привет, мир 🎉 é line1\r\nline2\t\"q\" \\ /   <>&  "
	// Hand-written JSON escapes: \u escapes, surrogate pair, CRLF escapes, escaped quote/backslash/slash.
	content := `{"content_type":"text","parts":["Привет, мир 🎉 é line1\r\nline2\t\"q\" \\ \/   <>&  "]}`
	doc := `{"id":"c5","mapping":{` + node("a", "", nil, msg("ma", "user", 1.0, content)) + `}}`
	_, evs, _ := kinds(collect(t, snap(t, map[string]string{"conversations.json": "[" + doc + "]"})))
	if got := evs[0].Parts[0].Text; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestMultipleConversationsAndFiles(t *testing.T) {
	c2 := `{"id":"other","current_node":"a","mapping":{` + node("a", "", nil, msg("zz", "user", 1.0, text("second"))) + `}}`
	c3 := `{"title":"no id","mapping":{}}`
	s := snap(t, map[string]string{
		"conversations.json":     "[" + branching(`"n3"`) + "," + c2 + "," + c3 + "]",
		"conversations-001.json": "[" + strings.Replace(c2, `"other"`, `"third"`, 1) + "]",
		"user.json":              "not json at all",
		"chat.html":              "<html>",
	})
	s.Files = s.Files[:0]
	for _, n := range []string{"user.json", "conversations-001.json", "chat.html", "conversations.json"} {
		s.Files = append(s.Files, source.File{Path: n})
	}
	convs, _, ws := kinds(collect(t, s))
	var keys []string
	for _, c := range convs {
		keys = append(keys, c.Key)
	}
	if !reflect.DeepEqual(keys, []string{"c1", "other", "third"}) && !reflect.DeepEqual(keys, []string{"third", "c1", "other"}) {
		t.Fatalf("keys %v", keys)
	}
	if len(ws) != 1 || ws[0].Code != "missing_conversation_id" || strings.Contains(ws[0].Message, "no id") {
		t.Fatalf("%+v", ws)
	}
	m, err := New().Inspect(context.Background(), s)
	if err != nil || m.Files != 2 || m.Adapter != "chatgpt" {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestMalformedAndCancellation(t *testing.T) {
	good := branching(`"n3"`)
	s := snap(t, map[string]string{"conversations.json": "[" + good + `,{"id":"SECRETTEXT","mapping":{"a":{"message":}}}]`})
	st, _ := New().Open(context.Background(), s, source.Checkpoint{})
	var err error
	for err == nil {
		_, err = st.Next(context.Background())
	}
	if err == io.EOF || !strings.Contains(err.Error(), "conversations.json") || !strings.Contains(err.Error(), "element 1") || strings.Contains(err.Error(), "SECRETTEXT") {
		t.Fatalf("error: %v", err)
	}
	if _, err := New().Inspect(context.Background(), s); err == nil || !strings.Contains(err.Error(), "element 1") {
		t.Fatalf("inspect: %v", err)
	}
	s = snap(t, map[string]string{"conversations.json": `{"not":"array"}`})
	if _, err := New().Inspect(context.Background(), s); err == nil {
		t.Fatal("accepted non-array")
	}

	s = snap(t, map[string]string{"conversations.json": "[" + good + "," + good + "]"})
	ctx, cancel := context.WithCancel(context.Background())
	st, _ = New().Open(context.Background(), s, source.Checkpoint{})
	if _, err := st.Next(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := st.Next(ctx); err != context.Canceled {
		t.Fatalf("want cancel, got %v", err)
	}
	if _, err := New().Open(context.Background(), s, source.Checkpoint{Position: 1}); err == nil {
		t.Fatal("accepted nonzero checkpoint")
	}
}

func TestOversizedElement(t *testing.T) {
	big := `{"id":"c","pad":"` + strings.Repeat("a", source.MaxRecordBytes+2<<20) + `"}`
	s := snap(t, map[string]string{"conversations.json": "[" + big + "]"})
	st, _ := New().Open(context.Background(), s, source.Checkpoint{})
	_, err := st.Next(context.Background())
	if err == nil || !strings.Contains(err.Error(), "element 0") || !strings.Contains(err.Error(), "conversations.json") {
		t.Fatalf("%v", err)
	}
}

func TestDeterminism(t *testing.T) {
	// Shuffled-by-map-order mapping keys must not change output.
	s := snap(t, map[string]string{"conversations.json": "[" + branching(`"n3"`) + "," + branching(`"n3"`) + "]"})
	a := collect(t, s)
	for i := 0; i < 20; i++ {
		b := collect(t, s)
		if !reflect.DeepEqual(a, b) {
			t.Fatal("record sequences differ")
		}
	}
}

func TestTrailingDataRejected(t *testing.T) {
	good := branching(`"n3"`)
	for name, data := range map[string]string{"garbage": "[" + good + "] SECRETTEXT", "second document": "[" + good + "]\n[" + good + "]"} {
		s := snap(t, map[string]string{"conversations.json": data})
		if _, err := New().Inspect(context.Background(), s); err == nil || !strings.Contains(err.Error(), "conversations.json") || strings.Contains(err.Error(), "SECRETTEXT") {
			t.Fatalf("%s inspect: %v", name, err)
		}
		st, _ := New().Open(context.Background(), s, source.Checkpoint{})
		var err error
		for err == nil {
			_, err = st.Next(context.Background())
		}
		if err == io.EOF || !strings.Contains(err.Error(), "conversations.json") || strings.Contains(err.Error(), "SECRETTEXT") {
			t.Fatalf("%s open: %v", name, err)
		}
	}
	s := snap(t, map[string]string{"conversations.json": "[" + good + "]\n  \n"})
	if _, err := New().Inspect(context.Background(), s); err != nil {
		t.Fatalf("trailing whitespace rejected: %v", err)
	}
}

func TestNestedAudioTranscriptIsCanonicalText(t *testing.T) {
	content := `{"content_type":"multimodal_text","parts":[{"content_type":"audio_transcription","text":"sagte \"hallo\" é","direction":"in"},"plain",{"content_type":"audio_transcription","direction":"out"},{"content_type":"image_asset_pointer","asset_pointer":"x"}]}`
	conv := `[{"conversation_id":"c","current_node":"n1","mapping":{"n1":{"id":"n1","parent":null,"children":[],"message":` +
		`{"id":"m1","author":{"role":"assistant"},"create_time":5,"content":` + content + `}}}}]`
	_, evs, ws := kinds(collect(t, snap(t, map[string]string{"conversations.json": conv})))
	if len(evs) != 1 || len(ws) != 0 {
		t.Fatalf("%d events %v", len(evs), ws)
	}
	p := evs[0].Parts
	if len(p) != 4 || p[0].Kind != "audio_transcription" || p[0].Text != "sagte \"hallo\" é" || len(p[0].Raw) == 0 ||
		p[1].Kind != "text" || p[2].Kind != "audio_transcription" || p[2].Text != "" || p[3].Text != "" || evs[0].Role != "assistant" {
		t.Fatalf("%+v", p)
	}
	m, err := New().Inspect(context.Background(), snap(t, map[string]string{"conversations.json": conv}))
	if err != nil || m.Version != "2" {
		t.Fatalf("%v %q", err, m.Version)
	}
}
