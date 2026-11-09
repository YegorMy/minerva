package pilotrun

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/longmemeval/pilot"
)

var v2TestBuild = pilot.BuildPin{BinarySHA256: "bin", SourceRev: "rev"}

// v2RootFix is a finished parent fixture with a parent report file, a manifest/snapshot built by
// NewJudgeV2 and written into a fresh root, and the scripted judge backend wired as the parent's.
func v2RootFix(t *testing.T) (*v2Fix, *JudgeV2, V2Input) {
	t.Helper()
	f := newV2Fix(t, 4)
	f.e.Backends["haiku"] = f.be
	if err := os.MkdirAll(filepath.Join(f.e.RunRoot, "report"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.e.RunRoot, "report", "report.json"), []byte(`{"parent":"report"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(f.root, "v2root")
	v, err := f.e.NewJudgeV2(root, v2TestBuild)
	if err != nil {
		t.Fatal(err)
	}
	in := V2Input{Config: "/cfg.json", ConfigSHA256: "x", ParentRoot: f.e.RunRoot}
	if err := v.WriteRoot(in); err != nil {
		t.Fatal(err)
	}
	return f, v, in
}

func TestV2RootWriteIsImmutableAndRefusesAnotherManifest(t *testing.T) {
	f, v, in := v2RootFix(t)
	if err := v.WriteRoot(in); err != nil {
		t.Fatalf("identical rewrite refused: %v", err)
	}
	other, err := f.e.NewJudgeV2(v.Root, pilot.BuildPin{BinarySHA256: "other", SourceRev: "rev"})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.WriteRoot(in); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("a root with another manifest accepted: %v", err)
	}
	// a root bound by a run to another manifest is refused too
	root2 := filepath.Join(f.root, "bound")
	if err := os.MkdirAll(root2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root2, "RUN-judge-v2.json"), []byte(`{"manifest_sha256":"zzz"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := f.e.NewJudgeV2(root2, v2TestBuild)
	if err := b.WriteRoot(in); err == nil || !strings.Contains(err.Error(), "different manifest") {
		t.Fatalf("bound root accepted: %v", err)
	}
	// pilot root and dev parent are refused
	root3 := filepath.Join(f.root, "pilotroot")
	_ = os.MkdirAll(root3, 0o755)
	_ = os.WriteFile(filepath.Join(root3, "RUN-pilot.json"), []byte("{}"), 0o644)
	c, _ := f.e.NewJudgeV2(root3, v2TestBuild)
	if err := c.WriteRoot(in); err == nil {
		t.Fatal("pilot root accepted")
	}
	f.e.Dev = true
	if _, err := f.e.NewJudgeV2(root3, v2TestBuild); err == nil {
		t.Fatal("dev parent accepted")
	}
}

func TestV2PreflightFullSummaryReceiptGateAndRun(t *testing.T) {
	f, v, _ := v2RootFix(t)
	lv, err := LoadJudgeV2(f.e, v.Root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lv.PreflightFull(pilot.BuildPin{BinarySHA256: "elsewhere", SourceRev: "rev"}); err == nil {
		t.Fatal("a different binary passed preflight")
	}
	if _, err := lv.PreflightFull(pilot.BuildPin{BinarySHA256: "bin", SourceRev: "rev", Dirty: true}); err == nil {
		t.Fatal("a dirty binary passed preflight")
	}
	s, err := lv.PreflightFull(v2TestBuild)
	if err != nil {
		t.Fatal(err)
	}
	if s.Scheduled != 10 || s.Eligible != 6 || s.Unrun != 4 || s.OldFailed != 2 || s.MaxCalls != 300 || s.Concurrency != 2 || s.Stage != "judge-v2" || s.ParentCalls != 4 || s.V2CallsSoFar != 0 {
		t.Fatalf("%+v", s)
	}
	if f.be.Calls() != 0 {
		t.Fatal("preflight made a call")
	}
	if err := lv.RequireReceipt(s); err == nil {
		t.Fatal("run gate open without a receipt")
	}
	if err := lv.WriteReceipt(s); err != nil {
		t.Fatal(err)
	}
	if err := lv.RequireReceipt(s); err != nil {
		t.Fatal(err)
	}
	bad := s
	bad.IdentitySHA = "changed"
	if err := lv.RequireReceipt(bad); err == nil {
		t.Fatal("receipt of another identity accepted")
	}
	rep, err := lv.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = rep
	if f.be.Calls() != 6 {
		t.Fatalf("calls %d", f.be.Calls())
	}
	r, err := lv.BuildReport()
	if err != nil || r.Accounting.V2Calls != 6 || r.Denominator != 10 {
		t.Fatalf("%v %+v", err, r)
	}
}

func TestV2LoadRefusesTamperedStoredFiles(t *testing.T) {
	f, v, _ := v2RootFix(t)
	p := filepath.Join(v.Root, V2SnapshotFile)
	b, _ := os.ReadFile(p)
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), `"eligible": true`, `"eligible": false`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	lv, err := LoadJudgeV2(f.e, v.Root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lv.PreflightFull(v2TestBuild); err == nil {
		t.Fatal("tampered snapshot passed preflight")
	}
	if f.be.Calls() != 0 {
		t.Fatal("call before refusal")
	}
	if err := os.WriteFile(filepath.Join(v.Root, V2ManifestFile), []byte(`{"unknown":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadJudgeV2(f.e, v.Root); err == nil {
		t.Fatal("manifest with unknown fields accepted")
	}
}
