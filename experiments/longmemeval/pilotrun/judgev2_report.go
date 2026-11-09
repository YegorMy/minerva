package pilotrun

import (
	"fmt"
	"sort"

	"aluna/minerva/experiments/longmemeval/pilot"
)

// V2ReportSchema names the machine-readable judge v2 comparison report.
const V2ReportSchema = "lme-judge-v2-report/1"

// V2Row is one scheduled key: the old and new outcome side by side.
type V2Row struct {
	Key         string   `json:"key"`
	Eligible    bool     `json:"eligible"`
	Old         string   `json:"old_outcome"`
	New         string   `json:"new_outcome"`
	NewAttempts int      `json:"new_attempts"`
	NewDiag     []string `json:"new_diagnostics,omitempty"`
}

// V2CellCompare puts the old and the new tally of one cell side by side.
type V2CellCompare struct {
	Cell pilot.Cell `json:"cell"`
	Old  Block      `json:"old"`
	New  Block      `json:"new"`
}

// V2Accounting covers both phases. The v2 calls are ADDITIONAL to the parent judge calls: the
// parent stage count is read from the same ledger and never reset. USD of subscription calls is
// unknown, not zero.
type V2Accounting struct {
	ParentStage     string `json:"parent_stage"`
	ParentCalls     int    `json:"parent_judge_calls"`
	V2Stage         string `json:"v2_stage"`
	V2Calls         int    `json:"v2_judge_calls"`
	V2CallCap       int    `json:"v2_call_cap"`
	TotalJudgeCalls int    `json:"total_judge_calls"`
	V2JournalCalls  int    `json:"v2_journal_attempts"`
	V2TokenUnknown  int    `json:"v2_calls_with_unknown_tokens"`
	SubscriptionUSD string `json:"subscription_usd"`
}

// V2Report is lme-judge-v2-report/1. Denominator is the full scheduled set (250 in the pilot).
type V2Report struct {
	Schema         string `json:"schema"`
	Label          string `json:"label"`
	Exploratory    string `json:"note"`
	ManifestSHA256 string `json:"manifest_sha256"`
	ParentManifest string `json:"parent_manifest_sha256"`
	ParentReport   string `json:"parent_report_sha256"`
	SnapshotSHA256 string `json:"snapshot_sha256"`
	Denominator    int    `json:"denominator"`
	Eligible       int    `json:"eligible"`

	Old   Block           `json:"old_overall"`
	New   Block           `json:"new_overall"`
	Cells []V2CellCompare `json:"cells"`

	// Transitions[old][new] counts over the eligible keys; outcomes: yes, no, unparsed, failed,
	// unknown, budget_stopped, missing.
	Transitions map[string]map[string]int `json:"transitions"`
	YesToNo     []string                  `json:"yes_to_no"`
	NoToYes     []string                  `json:"no_to_yes"`
	// OldFailures are the eligible keys the old judge did not parse (old failed/unknown/unparsed/
	// stopped), each with its new outcome. They are NOT part of the yes/no flip counts.
	OldFailures []V2Row `json:"old_judge_failures"`
	// NewFailures are the eligible keys the new judge did not parse.
	NewFailures []V2Row `json:"new_judge_failures"`

	DiagnosticCounts map[string]int `json:"explanation_diagnostics"`
	Rows             []V2Row        `json:"rows"`
	Accounting       V2Accounting   `json:"accounting"`
}

func oldOutcome(r pilot.JudgeRecord) string {
	if r.State == pilot.StateOk {
		return string(r.Verdict)
	}
	return string(r.State)
}

// BuildReport reads the parent evidence and the v2 journals (read-only) and compares old and new
// judgments over the exact scheduled set. A damaged or incomplete evidence set refuses the report.
func (v *JudgeV2) BuildReport() (*V2Report, error) {
	if err := v.ValidateEvidence(); err != nil {
		return nil, err
	}
	msha, err := v.M.SHA256()
	if err != nil {
		return nil, err
	}
	ssha, err := v.Snap.SHA256()
	if err != nil {
		return nil, err
	}
	keys := v.Snap.Keys()
	olds, err := v.Parent.JudgeRecords()
	if err != nil {
		return nil, err
	}
	news, err := v.Records()
	if err != nil {
		return nil, err
	}
	oldBy := map[pilot.CellKey]pilot.JudgeRecord{}
	for _, r := range olds {
		oldBy[r.Key] = r
	}
	newBy := map[pilot.CellKey]V2Record{}
	for _, r := range news {
		newBy[r.Key] = r
	}
	rep := &V2Report{Schema: V2ReportSchema, Label: pilot.JudgeLabel, ManifestSHA256: msha, ParentManifest: v.M.ParentManifestSHA256,
		ParentReport: v.M.ParentReportSHA256, SnapshotSHA256: ssha, Denominator: len(keys), Eligible: v.Snap.Eligible(),
		Exploratory: "exploratory judge-v2 rescore of an already inspected pilot; not evidence that the new judge is more accurate",
		Transitions: map[string]map[string]int{}, DiagnosticCounts: map[string]int{}}
	oldTally := func(pred func(pilot.CellKey) bool) (Block, error) {
		var exp []pilot.CellKey
		var sub []pilot.JudgeRecord
		for _, k := range keys {
			if pred(k) {
				exp = append(exp, k)
				if r, ok := oldBy[k]; ok {
					sub = append(sub, r)
				}
			}
		}
		t, err := pilot.Tally(exp, sub)
		return block(t), err
	}
	newTally := func(pred func(pilot.CellKey) bool) (Block, error) {
		var exp []pilot.CellKey
		var sub []V2Record
		for _, k := range keys {
			if pred(k) {
				exp = append(exp, k)
				if r, ok := newBy[k]; ok {
					sub = append(sub, r)
				}
			}
		}
		t, err := TallyV2(exp, sub)
		return block(t), err
	}
	all := func(pilot.CellKey) bool { return true }
	if rep.Old, err = oldTally(all); err != nil {
		return nil, err
	}
	if rep.New, err = newTally(all); err != nil {
		return nil, err
	}
	for _, c := range v.Parent.cells() {
		inCell := func(k pilot.CellKey) bool {
			return k.Representation == c.Representation && k.ExtractorProfile == c.ExtractorProfile
		}
		cc := V2CellCompare{Cell: c}
		if cc.Old, err = oldTally(inCell); err != nil {
			return nil, err
		}
		if cc.New, err = newTally(inCell); err != nil {
			return nil, err
		}
		rep.Cells = append(rep.Cells, cc)
	}
	for _, en := range v.Snap.Entries {
		row := V2Row{Key: en.Key.String(), Eligible: en.Eligible, Old: string(pilot.StateMissing), New: string(pilot.StateMissing)}
		if r, ok := oldBy[en.Key]; ok {
			row.Old = oldOutcome(r)
		}
		if r, ok := newBy[en.Key]; ok {
			row.New, row.NewAttempts, row.NewDiag = r.Outcome(), len(r.Attempts), r.Diagnostics
			for _, d := range r.Diagnostics {
				rep.DiagnosticCounts[d]++
			}
		}
		rep.Rows = append(rep.Rows, row)
		if !en.Eligible {
			continue
		}
		if rep.Transitions[row.Old] == nil {
			rep.Transitions[row.Old] = map[string]int{}
		}
		rep.Transitions[row.Old][row.New]++
		switch {
		case row.Old == "yes" && row.New == "no":
			rep.YesToNo = append(rep.YesToNo, row.Key)
		case row.Old == "no" && row.New == "yes":
			rep.NoToYes = append(rep.NoToYes, row.Key)
		}
		if row.Old != "yes" && row.Old != "no" {
			rep.OldFailures = append(rep.OldFailures, row)
		}
		if row.New != "yes" && row.New != "no" {
			rep.NewFailures = append(rep.NewFailures, row)
		}
	}
	t, err := v.Parent.Ledger.Totals()
	if err != nil {
		return nil, fmt.Errorf("judge v2 report: ledger cannot be read or replayed: %w", err)
	}
	parentStage := v.M.ParentStage
	views, err := ReadTasks(v.dir())
	if err != nil {
		return nil, err
	}
	journalCalls := 0
	for _, tv := range views {
		journalCalls += len(tv.Attempts)
	}
	rep.Accounting = V2Accounting{ParentStage: parentStage, ParentCalls: t.SubscriptionStage[parentStage].Calls, V2Stage: v.M.Stage,
		V2Calls: t.SubscriptionStage[v.M.Stage].Calls, V2CallCap: v.M.MaxCalls, V2JournalCalls: journalCalls,
		V2TokenUnknown: t.SubscriptionStage[v.M.Stage].TokenUnknownCalls, SubscriptionUSD: "unknown"}
	rep.Accounting.TotalJudgeCalls = rep.Accounting.ParentCalls + rep.Accounting.V2Calls
	sort.Strings(rep.YesToNo)
	sort.Strings(rep.NoToYes)
	return rep, nil
}
