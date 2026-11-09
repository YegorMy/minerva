package pilotrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"aluna/minerva/experiments/longmemeval/pilot"
)

func (v *JudgeV2) wantDescriptor(msha, ssha string) (v2Descriptor, error) {
	ledger, err := canonPath(v.Parent.Ledger.Path)
	if err != nil {
		return v2Descriptor{}, err
	}
	return v2Descriptor{Schema: V2RootSchema, ManifestSHA: msha, ParentManifest: v.M.ParentManifestSHA256, SnapshotSHA: ssha, Ledger: ledger}, nil
}

// ValidateEvidence is the read-only proof that the manifest, snapshot, parent evidence, ledger and
// v2 journal belong together. It builds no backend, needs no credentials, makes no call, writes
// nothing and does not apply the call-cap gate, so a report stays available after the cap is
// reached. The report and the preflight share it.
func (v *JudgeV2) ValidateEvidence() error {
	_, _, _, err := v.evidence()
	return err
}

func (v *JudgeV2) evidence() ([]v2Item, string, string, error) {
	p := v.Parent
	if p == nil || p.Ledger == nil || len(p.BlindSeed) < 16 || v.Root == "" {
		return nil, "", "", errors.New("judge v2: environment is incomplete")
	}
	if p.Dev {
		return nil, "", "", errors.New("judge v2: the parent must be the pilot run, not the dev check")
	}
	if err := v.M.Validate(); err != nil {
		return nil, "", "", err
	}
	msha, err := v.M.SHA256()
	if err != nil {
		return nil, "", "", err
	}
	if err := v.Snap.Validate(); err != nil {
		return nil, "", "", err
	}
	ssha, err := v.Snap.SHA256()
	if err != nil {
		return nil, "", "", err
	}
	switch {
	case v.M.SnapshotSHA256 != ssha:
		return nil, "", "", errors.New("judge v2: manifest does not pin this snapshot")
	case v.M.ParentManifestSHA256 != p.ManifestSHA || v.M.ParentReportSHA256 != v.ParentReportSHA:
		return nil, "", "", errors.New("judge v2: manifest does not pin the live parent manifest/report")
	case v.M.Scheduled != len(v.Snap.Entries) || v.M.Eligible != v.Snap.Eligible():
		return nil, "", "", errors.New("judge v2: manifest counts differ from the snapshot")
	case v.M.ParentStage != p.stageJudge():
		return nil, "", "", errors.New("judge v2: the manifest parent stage is not the parent judge stage")
	}
	id, err := JudgeV2IdentitySHA256()
	if err != nil {
		return nil, "", "", err
	}
	if v.M.PromptSetSHA256 != PromptSetV2SHA256() || v.M.InputTemplateSHA256 != InputTemplateV2SHA256() || v.M.SchemaSHA256 != JudgeV2SchemaSHA256() ||
		v.M.ParserID != JudgeV2ParserID || v.M.EnvelopeID != pilot.JudgeV2EnvelopeID || v.M.GoldFormatID != pilot.GoldFormatID ||
		v.M.RetryPolicyID != pilot.JudgeV2RetryPolicyID || v.M.IdentitySHA256 != id {
		return nil, "", "", errors.New("judge v2: prompt/template/schema/parser identity differs from this build")
	}
	prof, err := p.profile(v.M.ProfileID)
	if err != nil {
		return nil, "", "", err
	}
	if prof.Role != pilot.RoleJudge || prof.ProfileSHA256 != v.M.ProfileSHA256 || prof.Model != v.M.Model {
		return nil, "", "", errors.New("judge v2: judge profile differs from the parent manifest")
	}
	// The settings bytes of the pinned judge profile, parsed and compared with its declaration.
	if err := checkProfileSettings(prof, p.Settings[prof.ID]); err != nil {
		return nil, "", "", fmt.Errorf("judge v2: %w", err)
	}
	if root, perr := canonPath(v.Root); perr == nil {
		if parent, perr := canonPath(p.RunRoot); perr == nil && root == parent {
			return nil, "", "", errors.New("judge v2: the judge v2 root must differ from the parent run root")
		}
	}
	for _, f := range []string{"RUN-pilot.json", "RUN-dev.json"} {
		if _, err := os.Stat(filepath.Join(v.Root, f)); err == nil {
			return nil, "", "", errors.New("judge v2: the root is a pilot run root")
		}
	}
	if err := p.VerifyV2Snapshot(v.Snap, v.ParentReportSHA); err != nil {
		return nil, "", "", err
	}
	if err := v.checkLedgerBinding(); err != nil {
		return nil, "", "", err
	}
	rows, _, err := p.AnswerRows()
	if err != nil {
		return nil, "", "", err
	}
	byKey := map[pilot.CellKey]AnswerRow{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	var items []v2Item
	for _, en := range v.Snap.Entries {
		if !en.Eligible {
			continue
		}
		pi := p.Private[en.Key.Case]
		b := BlindID(p.BlindSeed, en.Key)
		items = append(items, v2Item{Entry: en, Blind: b, Req: pilot.JudgeRequest{BlindID: b, PromptID: en.PromptID,
			Question: p.CaseIn[en.Key.Case].Question.Question, Gold: pi.Gold, Hypothesis: byKey[en.Key].Hypothesis()}})
	}
	if err := v.checkRootAndJournal(msha, ssha, items); err != nil {
		return nil, "", "", err
	}
	return items, msha, ssha, nil
}

// checkLedgerBinding binds the shared ledger to the parent's budget pin and history: it must be
// the pinned LME ledger extending the frozen historical prefix, hold at least as many parent
// judge-stage calls as the parent judge journal attempted, and at least as many v2-stage calls as
// the v2 journal attempted. An emptied or replaced ledger cannot yield a parent count of zero.
func (v *JudgeV2) checkLedgerBinding() error {
	p := v.Parent
	if err := p.checkLedgerPin(); err != nil {
		return fmt.Errorf("judge v2: %w", err)
	}
	t, err := p.Ledger.Totals()
	if err != nil {
		return fmt.Errorf("judge v2: ledger cannot be read or replayed: %w", err)
	}
	parentViews, err := ReadTasks(p.judgeDir())
	if err != nil {
		return err
	}
	parentAttempts := 0
	for _, tv := range parentViews {
		parentAttempts += len(tv.Attempts)
	}
	if got := t.SubscriptionStage[v.M.ParentStage].Calls; got < parentAttempts {
		return fmt.Errorf("judge v2: the ledger records %d parent judge calls but the parent judge journal made %d (replaced or truncated ledger)", got, parentAttempts)
	}
	views, err := ReadTasks(v.dir())
	if err != nil {
		return err
	}
	v2Attempts := 0
	for _, tv := range views {
		v2Attempts += len(tv.Attempts)
	}
	if got := t.SubscriptionStage[v.M.Stage].Calls; got < v2Attempts {
		return fmt.Errorf("judge v2: the ledger records %d v2 calls but the v2 journal made %d", got, v2Attempts)
	}
	return nil
}

// checkRootAndJournal verifies the root descriptor (when the root has one) and that the v2 journal
// holds only the tasks of the eligible keys, each within the attempt limit. A journal without a
// descriptor is unbound evidence and refused. A root that never started is valid.
func (v *JudgeV2) checkRootAndJournal(msha, ssha string, items []v2Item) error {
	want, err := v.wantDescriptor(msha, ssha)
	if err != nil {
		return err
	}
	b, derr := os.ReadFile(filepath.Join(v.Root, "RUN-judge-v2.json"))
	hasDesc := derr == nil
	switch {
	case derr == nil:
		var have v2Descriptor
		if json.Unmarshal(b, &have) != nil || have != want {
			return fmt.Errorf("judge v2: root %s is bound to another manifest, snapshot or ledger (a revised judge needs a new root)", v.Root)
		}
	case !os.IsNotExist(derr):
		return derr
	}
	views, err := ReadTasks(v.dir())
	if err != nil {
		return err
	}
	blinds := map[string]bool{}
	for _, en := range v.Snap.Entries {
		if en.Eligible {
			blinds[BlindID(v.Parent.BlindSeed, en.Key)] = true
		}
	}
	// the expected request/task identity of every eligible task, built exactly as Run builds it
	tasks, err := v.expectedTasks(items)
	if err != nil {
		return err
	}
	wantIdent := map[string]string{}
	for _, t := range tasks {
		wantIdent[t.ID] = t.Identity
	}
	for id, tv := range views {
		if !hasDesc {
			return errors.New("judge v2: the root holds a journal but no run descriptor")
		}
		if !blinds[id] {
			return errors.New("judge v2: the v2 journal holds a task that is not an eligible scheduled key")
		}
		if tv.Identity != "" && tv.Identity != wantIdent[id] {
			return errors.New("judge v2: a journal task differs from the expected v2 request identity (another judge or request)")
		}
		if len(tv.Attempts) > v.M.MaxAttempts {
			return fmt.Errorf("judge v2: a journal task has %d attempts, above the limit %d", len(tv.Attempts), v.M.MaxAttempts)
		}
	}
	return nil
}
