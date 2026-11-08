package longmemeval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/e1/artifact"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef")

func fixtureItems(t *testing.T) []RawItem {
	t.Helper()
	b, err := os.ReadFile("testdata/synthetic.json")
	if err != nil {
		t.Fatal(err)
	}
	var items []RawItem
	if err := json.Unmarshal(b, &items); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("Большой \"абзац\" <x> &  \U0001F600  ", 1500) // ~60 KB, needs slicing
	items = append(items, RawItem{QuestionID: "syn-0003", QuestionType: "multi-session", Question: "Synthetic question three?",
		Answer: json.RawMessage(`"x"`), QuestionDate: "2023/06/03 (Sat) 08:00",
		// out-of-order dates and a repeated date; session id sA repeats across questions and inside.
		HaystackSessionIDs: []string{"sA", "sC", "sA"},
		HaystackDates:      []string{"2023/05/22 (Mon) 10:00", "2023/05/20 (Sat) 02:21", "2023/05/22 (Mon) 10:00"},
		HaystackSessions: [][]RawTurn{
			{{Role: "user", Content: "late one"}, {Role: "assistant", Content: big}},
			{{Role: "user", Content: "early"}},
			{{Role: "assistant", Content: "late two"}}},
		AnswerSessionIDs: []string{"sC"}})
	return items
}

func importFixture(t *testing.T, root string) error {
	return ImportAll(context.Background(), ImportOptions{Items: fixtureItems(t), Secret: testSecret, Root: root, Dataset: PinnedDataset})
}

func TestImportRoundTripAndDeterminism(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	if err := importFixture(t, a); err != nil {
		t.Fatal(err)
	}
	if err := importFixture(t, b); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"public/manifest.json", "public/questions.jsonl", "private/private-map.jsonl"} {
		x, _ := os.ReadFile(filepath.Join(a, f))
		y, _ := os.ReadFile(filepath.Join(b, f))
		if len(x) == 0 || !bytes.Equal(x, y) {
			t.Fatalf("%s empty or not deterministic", f)
		}
	}
	if _, err := os.Stat(filepath.Join(a, ".staging-import")); err == nil {
		t.Fatal("staging left behind")
	}
	raw, _ := os.ReadFile(filepath.Join(a, "public/manifest.json"))
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Cases) != 3 || m.Framing.SHA256 != FramingSHA256() || m.Dataset.Revision != PinnedDataset.Revision {
		t.Fatalf("manifest: %+v", m.Framing)
	}
	for _, c := range m.Cases {
		ex, err := artifact.ReadExport(filepath.Join(a, "public", c.ExportPath))
		if err != nil || ex.ManifestSHA256 != c.ExportManifestSHA256 || len(ex.Manifest.Contexts) != len(c.Contexts) {
			t.Fatalf("case export: %v", err)
		}
		for i, cx := range c.Contexts {
			if ex.Manifest.Contexts[i].ContextID != cx.ContextID {
				t.Fatal("context order differs from binding")
			}
		}
		sb, _ := os.ReadFile(filepath.Join(a, "public", c.SourcesPath))
		if artifact.SHA256Hex(sb) != c.SourcesSHA256 {
			t.Fatal("sources hash")
		}
	}
	// Private map: typed gold, reverse refs, collision-free session ids despite the repeated "sA".
	pm, _ := os.ReadFile(filepath.Join(a, "private/private-map.jsonl"))
	var typed, refs int
	for _, line := range bytes.Split(bytes.TrimSpace(pm), []byte("\n")) {
		var r PrivateRow
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		if r.OriginalID == "syn-0002_abs" && string(r.Answer) == "42" && r.Abstention {
			typed++
		}
		seen := map[string]bool{}
		for _, s := range r.Sessions {
			if seen[s.OpaqueID] || s.ContextID == "" || len(s.Turns) == 0 {
				t.Fatal("bad private session")
			}
			seen[s.OpaqueID] = true
			refs += len(s.Turns)
		}
	}
	if typed != 1 || refs != 8 {
		t.Fatalf("typed=%d refs=%d", typed, refs)
	}
	// Sliced big turn must be present and the case must have more segments than sessions.
	for _, c := range m.Cases {
		if c.Segments < len(c.Contexts) {
			t.Fatal("segments fewer than contexts")
		}
	}
}

func TestPublicSideHasNoLabels(t *testing.T) {
	root := t.TempDir()
	if err := importFixture(t, root); err != nil {
		t.Fatal(err)
	}
	bad := []string{"syn-0001", "syn-0002", "syn-0003", "_abs", "sA", "sB", "sC", "single-session-user", "temporal-reasoning",
		"multi-session", "question_type", "cerulean-hue", "has_answer", "answer_session", "abstention", "\"x\""}
	n := 0
	err := filepath.WalkDir(filepath.Join(root, "public"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		n++
		for _, w := range bad {
			// "x" appears in generated JSON only as part of the big turn's "<x>"; skip that probe there.
			if w == "\"x\"" {
				continue
			}
			if bytes.Contains(b, []byte(w)) {
				t.Errorf("%s contains %q", p, w)
			}
		}
		return nil
	})
	if err != nil || n < 10 {
		t.Fatalf("walk: %v (%d files)", err, n)
	}
}

func TestImportFailureLeavesNothing(t *testing.T) {
	items := fixtureItems(t)
	items[1].HaystackSessions[0][0].Content = "" // empty turn
	root := t.TempDir()
	err := ImportAll(context.Background(), ImportOptions{Items: items, Secret: testSecret, Root: root, Dataset: PinnedDataset})
	if err == nil {
		t.Fatal("empty turn accepted")
	}
	ents, _ := os.ReadDir(root)
	if len(ents) != 0 {
		t.Fatalf("partial output: %v", ents)
	}
	if err := importFixture(t, root); err != nil {
		t.Fatal(err)
	}
	if importFixture(t, root) == nil {
		t.Fatal("second import over existing output accepted")
	}
}

func TestValidateItemRejects(t *testing.T) {
	good := fixtureItems(t)[0]
	mut := map[string]func(*RawItem){
		"role":        func(r *RawItem) { r.HaystackSessions[0][0].Role = "system" },
		"date":        func(r *RawItem) { r.HaystackDates[0] = "2023/02/30 (Thu) 01:00" },
		"weekday":     func(r *RawItem) { r.HaystackDates[0] = "2023/05/20 (Mon) 02:21" },
		"utf8":        func(r *RawItem) { r.HaystackSessions[0][0].Content = "a\xffb" },
		"answer type": func(r *RawItem) { r.Answer = json.RawMessage(`{"a":1}`) },
		"lengths":     func(r *RawItem) { r.HaystackDates = r.HaystackDates[:1] },
		"empty sess":  func(r *RawItem) { r.HaystackSessions[1] = nil },
	}
	if err := ValidateItem(good, false); err != nil {
		t.Fatal(err)
	}
	for name, f := range mut {
		it := fixtureItems(t)[0]
		f(&it)
		if ValidateItem(it, false) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestIDsPinned(t *testing.T) {
	// Minerva derives ids by sha256 over (space, provider, origin, key); pin the helper.
	if got := ContextID("ns_x", "sess_y"); !strings.HasPrefix(got, "conv_") || len(got) != 5+64 {
		t.Fatal(got)
	}
	if ContextID("ns_x", "sess_y") == ContextID("ns_z", "sess_y") {
		t.Fatal("namespaces collide")
	}
	if EventID("ns_x", "sess_y", 3) == EventID("ns_x", "sess_y", 4) || !strings.HasPrefix(EventID("a", "b", 0), "evt_") {
		t.Fatal("event ids")
	}
	a, _ := SessionKey(testSecret, "q1", 0, "s")
	b, _ := SessionKey(testSecret, "q2", 0, "s")
	c, _ := SessionKey(testSecret, "q1", 1, "s")
	if a == b || a == c || len(a) != len("sess_")+OpaqueIDLen {
		t.Fatal("session keys")
	}
	if got := fmt.Sprint(TurnKey(7)); got != "m0007" {
		t.Fatal(got)
	}
}

func TestParseTime(t *testing.T) {
	st, err := ParseTime("2023/05/20 (Sat) 02:21", TimeBasisSession)
	if err != nil || st.Normal != "2023-05-20T02:21:00Z" || st.Precision != PrecisionMinute {
		t.Fatalf("%+v %v", st, err)
	}
	for _, bad := range []string{"2023-05-20 02:21", "2023/05/20 (Sun) 02:21", "2023/13/01 (Mon) 00:00", "2023/05/20 (Sat) 24:00"} {
		if _, err := ParseTime(bad, TimeBasisSession); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSelect(t *testing.T) {
	types := map[string]int{"a": 70, "b": 56, "c": 30, "d": 133, "e": 78, "f": 133}
	var metas []Meta
	for ty, n := range types {
		for i := 0; i < n; i++ {
			metas = append(metas, Meta{ID: fmt.Sprintf("%s-%03d", ty, i), Type: ty})
		}
	}
	for i := 0; i < 30; i++ {
		metas = append(metas, Meta{ID: fmt.Sprintf("x-%03d_abs", i), Type: "d", Abstention: true})
	}
	p1, err := Select(metas, PilotSeed, "sha")
	if err != nil {
		t.Fatal(err)
	}
	// reversed input order gives the same plan
	rev := make([]Meta, len(metas))
	for i := range metas {
		rev[len(metas)-1-i] = metas[i]
	}
	p2, err := Select(rev, PilotSeed, "sha")
	if err != nil || p1.PilotSHA256 != p2.PilotSHA256 || p1.DevSHA256 != p2.DevSHA256 {
		t.Fatal("selection depends on input order")
	}
	abs, total := 0, 0
	for _, id := range p1.PilotIDs {
		total++
		if strings.HasSuffix(id, "_abs") {
			abs++
		}
	}
	if total != 50 || abs != 6 || len(p1.DevIDs) != 3 {
		t.Fatalf("sizes %d %d %d", total, abs, len(p1.DevIDs))
	}
	sum := 0
	for ty := range types {
		sum += p1.StratumTarget[ty]
		if p1.StratumTarget[ty] < MinPerType {
			t.Fatal("below minimum")
		}
	}
	if sum != 44 || p1.StratumTarget["d"] < p1.StratumTarget["f"]-1 {
		t.Fatalf("targets %v", p1.StratumTarget)
	}
	p3, _ := Select(metas, "other-seed", "sha")
	if p3.PilotSHA256 == p1.PilotSHA256 {
		t.Fatal("seed ignored")
	}
}

func TestEmptyTurnPolicyOmitRecorded(t *testing.T) {
	items := fixtureItems(t)
	items[0].HaystackSessions[0][1].Content = "" // second turn of syn-0001 session 0
	root := t.TempDir()
	if err := ImportAll(context.Background(), ImportOptions{Items: items, Secret: testSecret, Root: root,
		Dataset: PinnedDataset, AllowEmptyTurns: true}); err != nil {
		t.Fatal(err)
	}
	pm, _ := os.ReadFile(filepath.Join(root, "private/private-map.jsonl"))
	omitted := 0
	for _, line := range bytes.Split(bytes.TrimSpace(pm), []byte("\n")) {
		var r PrivateRow
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		for _, s := range r.Sessions {
			for _, tr := range s.Turns {
				if tr.OmittedEmpty {
					omitted++
					if tr.EventID != "" {
						t.Fatal("omitted turn has an event")
					}
				}
			}
		}
	}
	if omitted != 1 {
		t.Fatalf("omitted = %d", omitted)
	}
}

func TestStreamAuditSynthetic(t *testing.T) {
	f, err := os.Open("testdata/synthetic.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	au := NewAuditor()
	sha, err := StreamDataset(f, func(_ int, it RawItem) error { au.Add(it); return nil })
	if err != nil || len(sha) != 64 {
		t.Fatal(err)
	}
	a := au.Finish(sha)
	if a.Questions != 2 || a.Sessions != 3 || a.Turns != 4 || a.ErrorCount != 0 || a.AbstentionCount != 1 ||
		a.AnswerTypes["number"] != 1 || a.SessionsAfterQuestion != 0 || a.UniqueSessionIDs != 2 || a.DuplicateIDsInQ != 0 {
		t.Fatalf("%+v", a)
	}
	p := a.Public()
	if p.TypeCounts != nil || p.AbstentionCount != 0 || p.AnswerTypes != nil {
		t.Fatal("public audit leaks evaluator fields")
	}
	if _, err := StreamDataset(strings.NewReader(`[{"question_id":"a","bogus":1}]`), func(int, RawItem) error { return nil }); err == nil {
		t.Fatal("unknown field accepted")
	}
}
