package pilotrun

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

func TestReviewV2RejectActualBackendMismatch(t *testing.T) {
	for _, which := range []string{"model", "kind"} {
		t.Run(which, func(t *testing.T) {
			f := newV2Fix(t, 0)
			if which == "model" {
				f.be.model = "another-model"
			} else {
				f.be.kind = "codex-cli"
			}
			_, err := f.v.Run(context.Background())
			if err == nil || f.be.Calls() != 0 {
				t.Fatalf("actual %s mismatch admitted: err=%v calls=%d", which, err, f.be.Calls())
			}
		})
	}
}

func TestReviewV2RejectReplacementLedger(t *testing.T) {
	f := newV2Fix(t, 0)
	f.e.Ledger = artifact.OpenLedger(filepath.Join(t.TempDir(), "replacement.jsonl"))
	_, err := f.v.Run(context.Background())
	if err == nil || f.be.Calls() != 0 {
		rep, re := f.v.BuildReport()
		t.Fatalf("replacement ledger admitted: err=%v calls=%d reportErr=%v accounting=%+v", err, f.be.Calls(), re, rep.Accounting)
	}
}

func TestReviewV2ReportRejectChangedManifestAfterRun(t *testing.T) {
	f := newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.v.M.MaxAttempts = 2
	if rep, err := f.v.BuildReport(); err == nil {
		t.Fatalf("report relabelled old root as revised manifest: parsed=%d manifest=%s", rep.New.Parsed, rep.ManifestSHA256)
	}
}

func TestReviewV2ReportRejectChangedSnapshotAfterRun(t *testing.T) {
	f := newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.v.Snap.Entries = f.v.Snap.Entries[1:]
	if rep, err := f.v.BuildReport(); err == nil {
		t.Fatalf("report silently shrank frozen denominator: %d", rep.Denominator)
	}
}

func TestReviewV2OldJudgmentsArePinned(t *testing.T) {
	f := newV2Fix(t, 0)
	before, err := f.e.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if err = WriteReport(filepath.Join(f.e.RunRoot, "report"), before); err != nil {
		t.Fatal(err)
	}
	reportBytes, err := os.ReadFile(filepath.Join(f.e.RunRoot, "report/report.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := sha(reportBytes)
	snap, err := f.e.BuildV2Snapshot(h)
	if err != nil {
		t.Fatal(err)
	}
	f.v.Snap = snap
	f.v.ParentReportSHA = h
	f.v.M.ParentReportSHA256 = h
	f.reseal(t)
	p := filepath.Join(f.e.judgeDir(), journalName)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	b2 := bytes.ReplaceAll(b, []byte(`"verdict":"Yes"`), []byte(`"verdict":"No"`))
	if bytes.Equal(b, b2) {
		t.Fatal("fixture had no old yes")
	}
	if err = os.WriteFile(p, b2, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = f.v.Run(context.Background()); err == nil {
		rep, re := f.v.BuildReport()
		if re != nil {
			t.Fatal(re)
		}
		t.Fatalf("old judgments changed under unchanged parent report hash: before=%d after=%d calls=%d", before.Overall.Correct, rep.Old.Correct, f.be.Calls())
	}
}

func TestReviewV2ReportRejectForeignJournalTask(t *testing.T) {
	f := newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.v.dir(), journalName)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var first string
	var extra []byte
	for _, l := range bytes.Split(bytes.TrimSpace(b), []byte{'\n'}) {
		var r jrec
		if err = json.Unmarshal(l, &r); err != nil {
			t.Fatal(err)
		}
		if first == "" {
			first = r.Task
		}
		if r.Task != first {
			continue
		}
		r.Task = "foreign-task"
		r.AttemptID = "foreign-attempt"
		bb, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		extra = append(extra, append(bb, '\n')...)
	}
	if err = os.WriteFile(p, append(b, extra...), 0644); err != nil {
		t.Fatal(err)
	}
	if rep, err := f.v.BuildReport(); err == nil {
		t.Fatalf("foreign journal task ignored: scheduled=%d parsed=%d journalCalls=%d ledgerCalls=%d", rep.Denominator, rep.New.Parsed, rep.Accounting.V2JournalCalls, rep.Accounting.V2Calls)
	}
}

func TestReviewV2TallyRejectParsedVerdictHiddenByStop(t *testing.T) {
	k := pilot.CellKey{Case: "case_zz_a", Representation: pilot.Raw}
	r := V2Record{Key: k, State: pilot.StateBudgetStopped, BlindID: "blind", PromptID: pilot.PromptDefault, AttemptLimit: 3, StopReason: pilot.StopCallCap,
		Attempts: []V2Attempt{{N: 1, Ref: "ref", Status: runner.StatusOK, Received: true, RawVerdict: "yes", Parsed: pilot.VerdictYes}}}
	if tally, err := TallyV2([]pilot.CellKey{k}, []V2Record{r}); err == nil {
		t.Fatalf("parsed yes demoted to call-cap stop: %+v", tally)
	}
}

func TestReviewV2LoadedReportChecksParentReportPin(t *testing.T) {
	f, v, _ := v2RootFix(t)
	if _, err := v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.e.RunRoot, "report/report.json"), []byte(`{"different":"report"}`), 0644); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadJudgeV2(f.e, v.Root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loaded.PreflightFull(v2TestBuild); err == nil {
		t.Fatal("control: preflight should reject")
	}
	if rep, err := loaded.BuildReport(); err == nil {
		t.Fatalf("CLI report path accepts changed parent report: pinned=%s actual=%s parsed=%d", rep.ParentReport, loaded.ParentReportSHA, rep.New.Parsed)
	}
}

func TestReviewV2LoadedReportChecksStoredManifestBinding(t *testing.T) {
	f, v, _ := v2RootFix(t)
	if _, err := v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v.M.MaxAttempts = 2
	if err := os.WriteFile(filepath.Join(v.Root, V2ManifestFile), marshalV2(v.M), 0644); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadJudgeV2(f.e, v.Root)
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := loaded.BuildReport(); err == nil {
		t.Fatalf("CLI report relabelled prior journals with revised manifest %s", rep.ManifestSHA256)
	}
}

// R1: settings bytes / extra kinds under the Haiku pin.
func TestReviewV2RejectSettingsAndOtherCLIKinds(t *testing.T) {
	f := newV2Fix(t, 0)
	f.e.Settings["haiku"] = []byte(`{"provider":"claude-cli","binary_path":"/x/bin","model":"haiku","model_revision":"r2"}`)
	if _, err := f.v.Run(context.Background()); err == nil || f.be.Calls() != 0 {
		t.Fatalf("changed settings bytes admitted: %v calls %d", err, f.be.Calls())
	}
	f = newV2Fix(t, 0)
	f.be.kind = "opencode-cli"
	if _, err := f.v.Run(context.Background()); err == nil || f.be.Calls() != 0 {
		t.Fatalf("opencode backend admitted: %v calls %d", err, f.be.Calls())
	}
	// control: the pinned backend is admitted
	f = newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// R2: an emptied ledger at the pinned path cannot reset the parent count to zero.
func TestReviewV2RejectEmptiedLedgerAtPinnedPath(t *testing.T) {
	f := newV2Fix(t, 0)
	if err := os.WriteFile(f.e.Ledger.Path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Run(context.Background()); err == nil || f.be.Calls() != 0 {
		t.Fatalf("emptied ledger admitted: %v calls %d", err, f.be.Calls())
	}
}

func TestReviewV2RejectWrongParentStage(t *testing.T) {
	f := newV2Fix(t, 0)
	f.v.M.ParentStage = "answer"
	if _, err := f.v.Run(context.Background()); err == nil || f.be.Calls() != 0 {
		t.Fatalf("wrong parent stage admitted: %v", err)
	}
}

// R3: the report needs neither a backend nor the cap gate, and stays available after the cap.
func TestReviewV2ReportWorksWithoutBackendAfterCapAndNotStarted(t *testing.T) {
	f := newV2Fix(t, 0)
	if rep, err := f.v.BuildReport(); err != nil || rep.Denominator != 10 {
		t.Fatalf("not-started root: %v", err)
	}
	f.script(func(int, runner.Request) runner.Completion {
		return jsonCompletion(`{"explanation":"ok","verdict":"yes"}`)
	})
	f.v.M.MaxCalls = f.v.M.Eligible
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.v.Backend = nil
	rep, err := f.v.BuildReport()
	if err != nil || rep.Accounting.V2Calls != f.v.M.Eligible || rep.Denominator != 10 {
		t.Fatalf("report after cap: %v %+v", err, rep)
	}
}

// R5: a final parsed verdict can never hide under any other state.
func TestReviewV2ValidateRejectsParsedVerdictUnderAnyOtherState(t *testing.T) {
	k := pilot.CellKey{Case: "case_zz_a", Representation: pilot.Raw}
	for _, v := range []pilot.Verdict{pilot.VerdictYes, pilot.VerdictNo} {
		raw := string(v)
		for _, st := range []pilot.RowState{pilot.StateBudgetStopped, pilot.StateFailed, pilot.StateUnknown, pilot.StateUnparsed} {
			r := V2Record{Key: k, State: st, BlindID: "blind", PromptID: pilot.PromptDefault, AttemptLimit: 3, StopReason: pilot.StopCallCap,
				Attempts: []V2Attempt{{N: 1, Ref: "ref", Status: runner.StatusOK, Received: true, RawVerdict: raw, Parsed: v}}}
			if err := r.Validate(); err == nil {
				t.Fatalf("%s hidden under %s", v, st)
			}
		}
	}
}
