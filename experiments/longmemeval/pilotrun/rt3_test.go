package pilotrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aluna/minerva/experiments/e1/extract"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

// setFreezeStages rewrites the stage of every freeze (all cells) or, when only is set, one lane.
func setFreezeStages(t *testing.T, p *preflight, stage string, only string) {
	t.Helper()
	for lane, arms := range p.freezes {
		if only != "" && lane != only {
			continue
		}
		for _, path := range arms {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var f extract.Freeze
			if err = json.Unmarshal(b, &f); err != nil {
				t.Fatal(err)
			}
			f.Stage = stage
			pfJSON(t, path, f)
		}
	}
}

// D1: the dev writer takes devcheck freezes and the loader/admission accept them in dev mode.
func TestDevWriterLoaderAndAdmissionAcceptDevcheckFreezes(t *testing.T) {
	p := newPreflight(t)
	setFreezeStages(t, p, "devcheck", "")
	p.inputsDoc.Mode = "dev"
	p.writeInputs(t)
	m := p.build(t)
	if m.Budget.StopOnExceeded != true {
		t.Fatalf("%+v", m.Budget)
	}
	e, err := LoadEnv(p.cfg, true, false)
	if err != nil {
		t.Fatalf("LoadEnv(dev): %v", err)
	}
	if err := e.validateRun(); err != nil {
		t.Fatalf("dev admission: %v", err)
	}
	if got := e.stageCap("devcheck"); got != e.stageCap(e.stageExtract("luna-ex")) || got == 0 {
		t.Fatalf("devcheck stage cap not kept: %v", got)
	}
	// the same devcheck freezes are not a pilot freeze set
	e.Dev = false
	if err := e.validateRun(); err == nil {
		t.Fatal("pilot admission accepted devcheck freezes")
	}
}

func TestPilotWriterRefusesDevcheckFreezesAndMixedStages(t *testing.T) {
	p := newPreflight(t)
	setFreezeStages(t, p, "devcheck", "")
	p.inputsDoc.Mode = "pilot"
	p.writeInputs(t)
	if _, err := BuildManifest(p.inputs); err == nil || !strings.Contains(err.Error(), "stage") {
		t.Fatalf("pilot mode must refuse devcheck freezes: %v", err)
	}
	p = newPreflight(t)
	p.inputsDoc.Mode = "dev"
	p.writeInputs(t)
	if _, err := BuildManifest(p.inputs); err == nil || !strings.Contains(err.Error(), "stage") {
		t.Fatalf("dev mode must refuse pilot freezes: %v", err)
	}
	setFreezeStages(t, p, "devcheck", "luna-ex") // mixed: one lane devcheck, the other extract:*
	if _, err := BuildManifest(p.inputs); err == nil {
		t.Fatal("mixed stages were accepted in dev mode")
	}
	p.inputsDoc.Mode = ""
	p.writeInputs(t)
	if _, err := BuildManifest(p.inputs); err == nil {
		t.Fatal("mixed stages were accepted with an inferred mode")
	}
	p.inputsDoc.Mode = "bogus"
	p.writeInputs(t)
	if _, err := BuildManifest(p.inputs); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("unknown mode: %v", err)
	}
}

// D4: a root bound in one mode refuses the other mode (whatever the manifest), while the same
// mode and manifest resumes.
func TestRunRootRefusesForeignModeBothWays(t *testing.T) {
	for _, firstDev := range []bool{false, true} {
		e, _, _ := testEnv(t)
		e.Dev = firstDev
		unlock, err := e.bindRunRoot()
		if err != nil {
			t.Fatal(err)
		}
		unlock()
		if unlock, err = e.bindRunRoot(); err != nil {
			t.Fatalf("resume with the same mode and manifest: %v", err)
		}
		unlock()
		e.Dev = !firstDev
		e.ManifestSHA = "another-manifest"
		if unlock, err = e.bindRunRoot(); err == nil {
			unlock()
			t.Fatalf("firstDev=%v: same root admitted both modes", firstDev)
		}
		e.ManifestSHA = "" // even an identical manifest hash must not cross modes
		e.Dev = !firstDev
		if unlock, err = e.bindRunRoot(); err == nil {
			unlock()
			t.Fatalf("firstDev=%v: same root admitted the other mode with the same manifest", firstDev)
		}
	}
}

// D2: both extractor lanes of a case load the shared cached ExportUnits concurrently over real
// E1 export and ReadArm paths (run with -race).
type rt3Backend struct{ *fakeBE }

func (b *rt3Backend) Profile() runner.Profile {
	p := b.fakeBE.Profile()
	p.BaseURL = "https://api.openai.com/v1"
	return p
}

func TestExportUnitsSharedAcrossLanesIsRaceFree(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	exdir := filepath.Join(root, "export")
	mf, err := extract.ExportJSON(extract.ExportJSONOptions{InPath: "../../e1/extract/testdata/conv-02.json", OutDir: exdir, SnapshotID: "rt3"})
	if err != nil {
		t.Fatal(err)
	}
	var contexts []string
	for _, c := range mf.Contexts {
		contexts = append(contexts, c.ContextID)
	}
	be := &rt3Backend{&fakeBE{model: pilot.ModelLuna, fn: func(int, runner.Request) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"records":[]}`), Usage: okUsage()}
	}}}
	ledger := filepath.Join(root, "ledger.jsonl")
	runs := map[pilot.Cell]ArmRun{}
	cells := []pilot.Cell{{Representation: pilot.A, ExtractorProfile: "lane-one"}, {Representation: pilot.A, ExtractorProfile: "lane-two"}}
	for _, c := range cells {
		fp := testFreeze(t, ledger)
		b, _ := os.ReadFile(fp)
		var f extract.Freeze
		if err = json.Unmarshal(b, &f); err != nil {
			t.Fatal(err)
		}
		sb := []byte(`{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"gpt-6-luna","model_revision":"r","max_output_tokens":16000,"schema_mode":"none"}`)
		writeFile(t, f.RunnerSettings.Path, sb)
		f.RunnerSettings.SHA256 = sha(sb)
		f.BackendProfileID = c.ExtractorProfile
		pfJSON(t, fp, f)
		rd := filepath.Join(root, c.ExtractorProfile)
		rep, err := extract.Run(ctx, extract.Options{ExportDir: exdir, RunDir: rd, FreezePath: fp, Arm: "A", Backend: be, Concurrency: 1, InputWrap: WrapInput, WrapperID: WrapID()})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK != rep.Tasks {
			t.Fatalf("incomplete synthetic run %+v", rep)
		}
		runs[c] = ArmRun{RunDir: rd, FreezePath: fp, Arm: "A", Profile: be.Profile()}
	}
	for round := 0; round < 5; round++ {
		x := &ExportUnits{ExportDir: exdir, ContextIDs: contexts, Runs: runs}
		if _, err = x.Units(ctx, pilot.Cell{Representation: pilot.Raw}.Key("c", 0)); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, 2)
		for _, c := range cells {
			wg.Add(1)
			go func(c pilot.Cell) { defer wg.Done(); <-start; _, err := x.Units(ctx, c.Key("c", 0)); errs <- err }(c)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}
