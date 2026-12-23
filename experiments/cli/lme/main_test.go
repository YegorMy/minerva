package lme

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
)

func TestHelpSucceedsWithoutIO(t *testing.T) {
	t.Chdir(t.TempDir())
	forms := map[string]string{
		"--help": "Usage", "-h": "Usage", "help": "Usage",
		"audit --help": "minerva-lab lme audit", "audit -h": "minerva-lab lme audit",
		"select --help": "minerva-lab lme select", "select -h": "minerva-lab lme select",
		"import --help": "minerva-lab lme import", "import -h": "minerva-lab lme import",
		"import --dataset x --help": "minerva-lab lme import",
	}
	for form, want := range forms {
		var out bytes.Buffer
		if err := run(context.Background(), strings.Fields(form), &out); err != nil {
			t.Errorf("%q: %v", form, err)
		}
		if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "root") {
			t.Errorf("%q: help text lacks %q", form, want)
		}
	}
	if ents, _ := os.ReadDir("."); len(ents) != 0 {
		t.Fatalf("help created files: %v", ents)
	}
}

func TestErrorPathsPrintNothing(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{nil, {"bogus"}, {"audit"}, {"audit", "--dataset", "x"}, {"audit", "--bogus"},
		{"select", "--dataset", "x", "--root", "r", "stray"}, {"import", "--dataset", "nonexistent.json", "--root", "r"}} {
		var out bytes.Buffer
		if err := run(context.Background(), args, &out); err == nil {
			t.Errorf("%v accepted", args)
		}
		if out.Len() != 0 {
			t.Errorf("%v printed output on error", args)
		}
	}
	if ents, _ := os.ReadDir("."); len(ents) != 0 {
		t.Fatalf("error paths created files: %v", ents)
	}
}

var planTypes = []string{"knowledge-update", "multi-session", "single-session-assistant", "single-session-preference", "single-session-user", "temporal-reasoning"}

// syntheticDataset writes a 66-question dataset (6 types x 10 + 6 abstention) and pins it.
func syntheticDataset(t *testing.T, dir string) (path string, ids []string) {
	t.Helper()
	var items []lme.RawItem
	add := func(id, ty string) {
		yes := true
		items = append(items, lme.RawItem{QuestionID: id, QuestionType: ty, Question: "synthetic question " + id[len(id)-1:],
			Answer: json.RawMessage(`"synthetic gold"`), QuestionDate: "2023/06/01 (Thu) 09:00",
			HaystackSessionIDs: []string{"s-" + id}, HaystackDates: []string{"2023/05/20 (Sat) 02:21"},
			HaystackSessions: [][]lme.RawTurn{{{Role: "user", Content: "synthetic source", HasAnswer: &yes}}},
			AnswerSessionIDs: []string{"s-" + id}})
		ids = append(ids, id)
	}
	for _, ty := range planTypes {
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("%s-%d", ty, i), ty)
		}
	}
	for i := 0; i < 6; i++ {
		add(fmt.Sprintf("q-%d_abs", i), planTypes[0])
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, "dataset.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	saved := lme.PinnedDataset
	lme.PinnedDataset.SHA256 = artifact.SHA256Hex(raw)
	t.Cleanup(func() { lme.PinnedDataset = saved })
	return path, ids
}

func TestDatasetVariant(t *testing.T) {
	dir := t.TempDir()
	dataset, _ := syntheticDataset(t, dir)
	raw, err := os.ReadFile(dataset)
	if err != nil {
		t.Fatal(err)
	}
	sha := artifact.SHA256Hex(raw)
	root := filepath.Join(dir, "lme-m")
	if err := run(context.Background(), []string{"audit", "--dataset", dataset, "--root", root, "--variant", "m"}, io.Discard); err == nil {
		t.Fatal("variant m accepted without --dataset-sha256")
	}
	if err := run(context.Background(), []string{"audit", "--dataset", dataset, "--root", root, "--variant", "m", "--dataset-sha256", strings.Repeat("0", 64)}, io.Discard); err == nil {
		t.Fatal("wrong sha256 accepted")
	}
	for _, cmd := range []string{"audit", "select", "import"} {
		if err := run(context.Background(), []string{cmd, "--dataset", dataset, "--root", root, "--variant", "m", "--dataset-sha256", sha}, io.Discard); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
	var m lme.Manifest
	mb, _ := os.ReadFile(filepath.Join(root, "public/manifest.json"))
	if err := json.Unmarshal(mb, &m); err != nil || m.Dataset.File != "longmemeval_m_cleaned.json" || m.Dataset.SHA256 != sha || m.Dataset.Revision != lme.PinnedDataset.Revision {
		t.Fatalf("manifest dataset pin: %v %+v", err, m.Dataset)
	}
}

func TestPipelineKeepsPublicSideClean(t *testing.T) {
	dir := t.TempDir()
	dataset, ids := syntheticDataset(t, dir)
	root := filepath.Join(dir, "lme-v1")
	var stdout bytes.Buffer
	for _, args := range [][]string{{"audit"}, {"select"}, {"import"}} {
		if err := run(context.Background(), append(args, "--dataset", dataset, "--root", root), &stdout); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	forbidden := append([]string{"_abs", "synthetic gold", "has_answer", "question_type", "answer_session", "abstention"}, planTypes...)
	forbidden = append(forbidden, ids...)
	for _, id := range ids {
		forbidden = append(forbidden, "s-"+id)
	}
	scan := func(name string, b []byte) {
		for _, w := range forbidden {
			if bytes.Contains(b, []byte(w)) {
				t.Errorf("%s contains %q", name, w)
			}
		}
	}
	scan("stdout", stdout.Bytes())
	n := 0
	if err := filepath.WalkDir(filepath.Join(root, "public"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		n++
		scan(p, b)
		return err
	}); err != nil || n < 100 {
		t.Fatalf("walk: %v (%d files)", err, n)
	}
	for _, f := range []string{"public/audit.json", "public/manifest.json", "public/questions.jsonl"} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatal(err)
		}
	}
	priv, _ := os.ReadFile(filepath.Join(root, "private/audit-private.json"))
	if !bytes.Contains(priv, []byte("has_answer_turns")) || !bytes.Contains(priv, []byte("type_counts")) {
		t.Fatal("private audit lacks evaluator fields")
	}
	var m lme.Manifest
	mb, _ := os.ReadFile(filepath.Join(root, "public/manifest.json"))
	if err := json.Unmarshal(mb, &m); err != nil || m.Sample.PlanSHA256 == "" || m.Sample.PilotSHA256 == "" || len(m.Cases) != 53 {
		t.Fatalf("manifest binding: %v %+v", err, m.Sample)
	}
	// A committed import is never overwritten.
	if err := run(context.Background(), []string{"import", "--dataset", dataset, "--root", root}, io.Discard); err == nil {
		t.Fatal("second import accepted")
	}

	// Tampered plans are rejected before any secret or output is written.
	planRaw, _ := os.ReadFile(filepath.Join(root, "private/sample-plan.json"))
	var plan lme.SamplePlan
	if err := json.Unmarshal(planRaw, &plan); err != nil {
		t.Fatal(err)
	}
	zero := strings.Repeat("0", 64)
	tamper := map[string]func(*lme.SamplePlan){
		"schema": func(p *lme.SamplePlan) { p.Schema = "wrong-schema" },
		"all hashes": func(p *lme.SamplePlan) {
			p.DatasetSHA256, p.MethodSHA256, p.PilotSHA256, p.DevSHA256 = zero, zero, zero, zero
		},
		"stale pilot": func(p *lme.SamplePlan) { p.PilotSHA256 = zero },
		"swap": func(p *lme.SamplePlan) {
			p.PilotIDs[0], p.DevIDs[0] = p.DevIDs[0], p.PilotIDs[0]
			p.PilotSHA256, _ = lme.ListSHA256(p.PilotIDs)
			p.DevSHA256, _ = lme.ListSHA256(p.DevIDs)
		},
	}
	for name, f := range tamper {
		var p lme.SamplePlan
		_ = json.Unmarshal(planRaw, &p)
		f(&p)
		r2 := filepath.Join(dir, "tampered-"+strings.ReplaceAll(name, " ", "-"))
		if err := write(filepath.Join(r2, lme.PrivateDir, lme.PlanFile), p); err != nil {
			t.Fatal(err)
		}
		if err := cmdImport(context.Background(), dataset, lme.PinnedDataset, r2, "", false, io.Discard); err == nil {
			t.Errorf("%s: tampered plan imported", name)
		}
		if _, err := os.Stat(filepath.Join(r2, lme.PrivateDir, lme.SecretFile)); err == nil {
			t.Errorf("%s: secret written before plan verification", name)
		}
		if _, err := os.Stat(filepath.Join(r2, lme.PublicDir)); err == nil {
			t.Errorf("%s: public output created", name)
		}
	}
	_ = plan
}
