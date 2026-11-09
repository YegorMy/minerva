package pilotrun

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/model"
)

// acceptedAttempt finds the attempt whose payload the parent run accepted, re-validated against
// the packed allowlist exactly as AnswerRowOf does.
func acceptedAttempt(v *TaskView, allow map[model.SpanRef]bool) (int, bool) {
	if v == nil {
		return 0, false
	}
	for _, a := range v.Attempts {
		if a.Accepted {
			if _, err := ValidateAnswer(a.Payload, allow); err == nil {
				return a.N, true
			}
		}
	}
	return 0, false
}

// answerJournalSHA hashes the exact bytes of a cell's answer journal ("" bytes when absent).
func (e *Env) answerJournalSHA(c pilot.Cell) (string, error) {
	b, err := os.ReadFile(filepath.Join(e.answerDir(c), journalName))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return sha(b), nil
}

// BuildV2Snapshot derives the immutable parent snapshot from the parent run's answer journals and
// private/question data ONLY (never from a viewer HTML, an attribution packet or any rationale).
// Every scheduled key appears once: eligible when it has an accepted answer, else explicit unrun.
func (e *Env) BuildV2Snapshot(parentReportSHA string) (pilot.V2Snapshot, error) {
	s := pilot.V2Snapshot{Schema: pilot.JudgeV2SnapshotSchema, ParentManifestSHA256: e.ManifestSHA, ParentReportSHA256: parentReportSHA,
		AnswerJournals: map[string]string{}}
	for _, c := range e.cells() {
		h, err := e.answerJournalSHA(c)
		if err != nil {
			return s, err
		}
		s.AnswerJournals[cellName(c)] = h
	}
	if b, err := os.ReadFile(filepath.Join(e.judgeDir(), journalName)); err == nil || os.IsNotExist(err) {
		s.OldJudgeJournal = sha(b)
	} else {
		return s, err
	}
	olds, err := e.JudgeRecords()
	if err != nil {
		return s, err
	}
	oldBy := map[pilot.CellKey]string{}
	for _, r := range olds {
		oldBy[r.Key] = oldOutcome(r)
	}
	rows, recs, err := e.AnswerRows()
	if err != nil {
		return s, err
	}
	views := map[pilot.Cell]map[string]*TaskView{}
	for _, r := range rows {
		old := oldBy[r.Key]
		if old == "" {
			old = string(pilot.StateMissing)
		}
		ent := pilot.V2Entry{Key: r.Key, OldOutcome: old}
		pi, ok := e.Private[r.Key.Case]
		if !ok {
			return s, fmt.Errorf("case %s has no private row", r.Key.Case)
		}
		pid, err := pilot.JudgePromptID(pi.Type, pi.Abstention)
		if err != nil {
			return s, err
		}
		ent.PromptID = pid
		if r.State == pilot.StateOk {
			cell := pilot.Cell{Representation: r.Key.Representation, ExtractorProfile: r.Key.ExtractorProfile}
			if views[cell] == nil {
				if views[cell], err = ReadTasks(e.answerDir(cell)); err != nil {
					return s, err
				}
			}
			task, err := AnswerTaskID(e.runID("answer"), r.Key)
			if err != nil {
				return s, err
			}
			n, ok := acceptedAttempt(views[cell][task], AllowFromRecord(recs[r.Key]))
			if !ok {
				return s, fmt.Errorf("answer %s is ok but has no accepted attempt", r.Key)
			}
			aid, err := attemptID(task, n)
			if err != nil {
				return s, err
			}
			ent = pilot.V2Entry{Key: r.Key, Eligible: true, ParentTask: task, ParentAttempt: n, ParentAttemptID: aid,
				HypothesisSHA256: sha([]byte(r.Hypothesis())), QuestionSHA256: sha([]byte(e.CaseIn[r.Key.Case].Question.Question)),
				GoldSHA256: sha([]byte(pi.Gold)), PromptID: pid, OldOutcome: old}
		}
		s.Entries = append(s.Entries, ent)
	}
	s.SortEntries()
	return s, s.Validate()
}

// VerifyV2Snapshot proves a stored snapshot against the live parent evidence before any call:
// parent manifest/report pins, key set (missing, duplicate, foreign), answer journal hashes,
// accepted task/attempt linkage and the hashes of question, gold and hypothesis.
func (e *Env) VerifyV2Snapshot(s pilot.V2Snapshot, parentReportSHA string) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if s.ParentManifestSHA256 != e.ManifestSHA {
		return fmt.Errorf("judge v2 snapshot: parent manifest differs from the live run")
	}
	if s.ParentReportSHA256 != parentReportSHA {
		return fmt.Errorf("judge v2 snapshot: parent report hash differs")
	}
	keys, err := e.Keys()
	if err != nil {
		return err
	}
	want := map[pilot.CellKey]bool{}
	for _, k := range keys {
		want[k] = true
	}
	have := map[pilot.CellKey]bool{}
	for _, en := range s.Entries {
		if !want[en.Key] {
			return fmt.Errorf("judge v2 snapshot: foreign key %s", en.Key)
		}
		have[en.Key] = true
	}
	for _, k := range keys {
		if !have[k] {
			return fmt.Errorf("judge v2 snapshot: missing key %s", k)
		}
	}
	for _, c := range e.cells() {
		h, err := e.answerJournalSHA(c)
		if err != nil {
			return err
		}
		if s.AnswerJournals[cellName(c)] != h {
			return fmt.Errorf("judge v2 snapshot: answer journal of cell %s changed", cellName(c))
		}
	}
	live, err := e.BuildV2Snapshot(parentReportSHA)
	if err != nil {
		return err
	}
	if s.OldJudgeJournal != live.OldJudgeJournal {
		return fmt.Errorf("judge v2 snapshot: the parent judge journal changed (old judgments are pinned)")
	}
	if err := e.checkParentReportLink(parentReportSHA); err != nil {
		return err
	}
	for i, en := range s.Entries {
		l := live.Entries[i]
		switch {
		case en.Key != l.Key:
			return fmt.Errorf("judge v2 snapshot: key order differs at %s", en.Key)
		case en.Eligible != l.Eligible:
			return fmt.Errorf("judge v2 snapshot: eligibility of %s differs from the parent answers", en.Key)
		case en.ParentTask != l.ParentTask || en.ParentAttempt != l.ParentAttempt || en.ParentAttemptID != l.ParentAttemptID:
			return fmt.Errorf("judge v2 snapshot: parent task/attempt linkage of %s differs", en.Key)
		case en.HypothesisSHA256 != l.HypothesisSHA256:
			return fmt.Errorf("judge v2 snapshot: hypothesis of %s changed", en.Key)
		case en.OldOutcome != l.OldOutcome:
			return fmt.Errorf("judge v2 snapshot: the old judgment of %s differs from the pinned baseline", en.Key)
		case en.QuestionSHA256 != l.QuestionSHA256 || en.GoldSHA256 != l.GoldSHA256 || en.PromptID != l.PromptID:
			return fmt.Errorf("judge v2 snapshot: question/gold/prompt of %s changed", en.Key)
		}
	}
	return nil
}

// checkParentReportLink proves the parent report file is the pinned one AND that its overall
// judge tally is exactly the tally of the old judgments the snapshot pins as the baseline.
func (e *Env) checkParentReportLink(parentReportSHA string) error {
	b, err := os.ReadFile(filepath.Join(e.RunRoot, "report", "report.json"))
	if err != nil {
		return fmt.Errorf("parent report: %w", err)
	}
	if sha(b) != parentReportSHA {
		return fmt.Errorf("judge v2 snapshot: parent report hash differs")
	}
	var rep struct {
		Overall *Block `json:"overall_all_cells"`
	}
	if err := json.Unmarshal(b, &rep); err != nil || rep.Overall == nil {
		return fmt.Errorf("judge v2 snapshot: the parent report has no overall tally")
	}
	keys, err := e.Keys()
	if err != nil {
		return err
	}
	olds, err := e.JudgeRecords()
	if err != nil {
		return err
	}
	t, err := pilot.Tally(keys, olds)
	if err != nil {
		return err
	}
	if rep.Overall.JudgeTally != t {
		return fmt.Errorf("judge v2 snapshot: the parent report tally differs from the old judgments")
	}
	return nil
}
