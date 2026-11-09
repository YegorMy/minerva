package pilotrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

// V2RootSchema is the schema of the immutable judge v2 run-root descriptor.
const V2RootSchema = "lme-judge-v2-root/1"

type v2Descriptor struct {
	Schema         string `json:"schema"`
	ManifestSHA    string `json:"manifest_sha256"`
	ParentManifest string `json:"parent_manifest_sha256"`
	SnapshotSHA    string `json:"snapshot_sha256"`
	Ledger         string `json:"ledger"`
}

// JudgeV2 is a judge-only run over the frozen accepted answers of a finished parent run. It owns a
// NEW root with its own journals; the parent root, journals and report are only read.
type JudgeV2 struct {
	Parent          *Env // evidence of the finished parent run (read-only here)
	Root            string
	M               pilot.JudgeV2Manifest
	Snap            pilot.V2Snapshot
	ParentReportSHA string
	Backend         runner.Backend // the Haiku subscription backend (kind *-cli)
	Backoff         []time.Duration
}

func (v *JudgeV2) dir() string { return filepath.Join(v.Root, "judge-v2") }

func (v *JudgeV2) mapPath() string { return filepath.Join(v.Root, "private", "judge-v2-map.json") }

type v2Item struct {
	Entry pilot.V2Entry
	Blind string
	Req   pilot.JudgeRequest
}

// Preflight completes EVERY check before the first call and returns the task items of the
// eligible keys: manifest and pins, identity of prompts/template/schema/parser, snapshot against
// the live parent evidence, judge profile and backend, ledger, and root separation.
func (v *JudgeV2) Preflight() ([]v2Item, string, error) {
	p := v.Parent
	if p == nil || p.Ledger == nil || len(p.BlindSeed) < 16 || v.Backend == nil || v.Root == "" {
		return nil, "", errors.New("judge v2: environment is incomplete")
	}
	if err := v.M.Validate(); err != nil {
		return nil, "", err
	}
	msha, err := v.M.SHA256()
	if err != nil {
		return nil, "", err
	}
	if err := v.Snap.Validate(); err != nil {
		return nil, "", err
	}
	ssha, err := v.Snap.SHA256()
	if err != nil {
		return nil, "", err
	}
	switch {
	case v.M.SnapshotSHA256 != ssha:
		return nil, "", errors.New("judge v2: manifest does not pin this snapshot")
	case v.M.ParentManifestSHA256 != p.ManifestSHA || v.M.ParentReportSHA256 != v.ParentReportSHA:
		return nil, "", errors.New("judge v2: manifest does not pin the live parent manifest/report")
	case v.M.Scheduled != len(v.Snap.Entries) || v.M.Eligible != v.Snap.Eligible():
		return nil, "", errors.New("judge v2: manifest counts differ from the snapshot")
	}
	id, err := JudgeV2IdentitySHA256()
	if err != nil {
		return nil, "", err
	}
	if v.M.PromptSetSHA256 != PromptSetV2SHA256() || v.M.InputTemplateSHA256 != InputTemplateV2SHA256() || v.M.SchemaSHA256 != JudgeV2SchemaSHA256() ||
		v.M.ParserID != JudgeV2ParserID || v.M.EnvelopeID != pilot.JudgeV2EnvelopeID || v.M.GoldFormatID != pilot.GoldFormatID ||
		v.M.RetryPolicyID != pilot.JudgeV2RetryPolicyID || v.M.IdentitySHA256 != id {
		return nil, "", errors.New("judge v2: prompt/template/schema/parser identity differs from this build")
	}
	if k := v.Backend.Profile().Kind; len(k) <= 4 || k[len(k)-4:] != "-cli" {
		return nil, "", errors.New("judge v2: the judge backend must be a subscription (-cli) backend")
	}
	prof, err := p.profile(v.M.ProfileID)
	if err != nil {
		return nil, "", err
	}
	if prof.Role != pilot.RoleJudge || prof.ProfileSHA256 != v.M.ProfileSHA256 || prof.Model != v.M.Model {
		return nil, "", errors.New("judge v2: judge profile differs from the parent manifest")
	}
	if root, perr := canonPath(v.Root); perr == nil {
		if parent, perr := canonPath(p.RunRoot); perr == nil && root == parent {
			return nil, "", errors.New("judge v2: the judge v2 root must differ from the parent run root")
		}
	}
	for _, f := range []string{"RUN-pilot.json", "RUN-dev.json"} {
		if _, err := os.Stat(filepath.Join(v.Root, f)); err == nil {
			return nil, "", errors.New("judge v2: the root is a pilot run root")
		}
	}
	if err := p.VerifyV2Snapshot(v.Snap, v.ParentReportSHA); err != nil {
		return nil, "", err
	}
	rows, _, err := p.AnswerRows()
	if err != nil {
		return nil, "", err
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
	return items, msha, nil
}

// bindRoot makes the root belong to exactly one v2 manifest and ledger and serializes launchers.
func (v *JudgeV2) bindRoot(msha, ssha string) (func(), error) {
	if err := os.MkdirAll(v.Root, 0o755); err != nil {
		return nil, err
	}
	lk, err := os.OpenFile(filepath.Join(v.Root, "LAUNCH.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lk.Close()
		return nil, fmt.Errorf("judge v2: root %s is held by another launcher", v.Root)
	}
	unlock := func() { syscall.Flock(int(lk.Fd()), syscall.LOCK_UN); lk.Close() }
	ledger, err := canonPath(v.Parent.Ledger.Path)
	if err != nil {
		unlock()
		return nil, err
	}
	want := v2Descriptor{Schema: V2RootSchema, ManifestSHA: msha, ParentManifest: v.M.ParentManifestSHA256, SnapshotSHA: ssha, Ledger: ledger}
	path := filepath.Join(v.Root, "RUN-judge-v2.json")
	b, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		out, _ := json.MarshalIndent(want, "", " ")
		if err := artifact.WriteFileSync(path, append(out, '\n')); err != nil {
			unlock()
			return nil, err
		}
	case err != nil:
		unlock()
		return nil, err
	default:
		var have v2Descriptor
		if json.Unmarshal(b, &have) != nil || have != want {
			unlock()
			return nil, fmt.Errorf("judge v2: root %s is bound to another manifest, snapshot or ledger (a revised judge needs a new root)", v.Root)
		}
	}
	return unlock, nil
}

// Run judges every eligible answer once, with at most M.MaxAttempts attempts per task, through the
// durable v2 journal. Everything resumes from durable state: accepted tasks are never repeated and
// a stop leaves the full remainder explicit.
func (v *JudgeV2) Run(ctx context.Context) (RunReport, error) {
	items, msha, err := v.Preflight() // before any call, any journal, any file
	if err != nil {
		return RunReport{}, err
	}
	ssha, _ := v.Snap.SHA256()
	unlock, err := v.bindRoot(msha, ssha)
	if err != nil {
		return RunReport{}, err
	}
	defer unlock()
	// Evaluator-private owner map blind id -> row key; a stored map must agree exactly.
	m := map[string]string{}
	for _, it := range items {
		m[it.Blind] = it.Entry.Key.String()
	}
	if old, err := os.ReadFile(v.mapPath()); err == nil {
		var prev map[string]string
		if json.Unmarshal(old, &prev) != nil || len(prev) != len(m) {
			return RunReport{}, errors.New("judge v2: owner map differs from the stored one")
		}
		for k, val := range m {
			if prev[k] != val {
				return RunReport{}, errors.New("judge v2: owner map differs from the stored one")
			}
		}
	} else {
		mb, _ := json.MarshalIndent(m, "", " ")
		if err := writeReplace(v.mapPath(), mb); err != nil {
			return RunReport{}, err
		}
	}
	prof, _ := v.Parent.profile(v.M.ProfileID)
	runID, _ := artifact.HashArray("lme-judge-v2-run/1", msha)
	ex := &Exec{Stage: v.M.Stage, RunID: runID[:32], Dir: v.dir(), Backend: v.Backend, Ledger: v.Parent.Ledger, Workers: v.M.Concurrency,
		Timeout: time.Duration(v.M.TimeoutSeconds) * time.Second, Backoff: v.Backoff, Provider: "anthropic", Model: prof.Model, MaxCalls: v.M.MaxCalls}
	var tasks []CallTask
	for _, it := range items {
		req, ident, err := JudgeCallRequestV2(it.Req)
		if err != nil {
			return RunReport{}, err
		}
		probe := req
		probe.AttemptID = "identity"
		fp, err := runner.Fingerprint(probe, v.Backend.Profile())
		if err != nil {
			return RunReport{}, err
		}
		if ident, err = artifact.HashArray("lme-judge-task/3", ident, v.M.IdentitySHA256, prof.ID, prof.ProfileSHA256, fp, it.Entry.ParentAttemptID, it.Entry.HypothesisSHA256); err != nil {
			return RunReport{}, err
		}
		tasks = append(tasks, CallTask{ID: it.Blind, Identity: ident, Req: req, Accept: JudgeV2Accept, RetryOn: JudgeV2RetryOn, MaxAttempts: v.M.MaxAttempts})
	}
	j, err := OpenJournal(ex.Dir)
	if err != nil {
		return RunReport{}, err
	}
	defer j.Close()
	return ex.Run(ctx, j, tasks)
}

// Records derives the record of every scheduled key from the snapshot and the v2 journal: ok /
// unparsed / failed / unknown / budget_stopped for judged keys, unrun for keys without an accepted
// parent answer. An eligible key with no terminal state has no record and counts as missing.
func (v *JudgeV2) Records() ([]V2Record, error) {
	views, err := ReadTasks(v.dir())
	if err != nil {
		return nil, err
	}
	var out []V2Record
	for _, en := range v.Snap.Entries {
		b := BlindID(v.Parent.BlindSeed, en.Key)
		if !en.Eligible {
			out = append(out, V2Record{Key: en.Key, State: pilot.StateUnrun, BlindID: b, PromptID: en.PromptID, AttemptLimit: v.M.MaxAttempts})
			continue
		}
		if rec, ok := JudgeV2RecordOf(en.Key, b, en.PromptID, v.M.MaxAttempts, views[b]); ok {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key.String() < out[j].Key.String() })
	return out, nil
}
