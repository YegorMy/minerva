package pilotrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"syscall"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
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
// eligible keys: everything ValidateEvidence proves, plus the ACTUAL judge backend against the
// pinned judge profile (kind, model, effort, settings bytes). A backend of another model or CLI
// kind is refused here, before any call.
func (v *JudgeV2) Preflight() ([]v2Item, string, error) {
	if v.Backend == nil {
		return nil, "", errors.New("judge v2: environment is incomplete (no judge backend)")
	}
	items, msha, _, err := v.evidence()
	if err != nil {
		return nil, "", err
	}
	prof, err := v.Parent.profile(v.M.ProfileID)
	if err != nil {
		return nil, "", err
	}
	if k := v.Backend.Profile().Kind; len(k) <= 4 || k[len(k)-4:] != "-cli" {
		return nil, "", errors.New("judge v2: the judge backend must be a subscription (-cli) backend")
	}
	if err := v.Parent.checkProfile(prof, v.Backend, v.Parent.Settings[prof.ID]); err != nil {
		return nil, "", fmt.Errorf("judge v2: actual judge backend: %w", err)
	}
	// the task identities embed the backend profile: the actual one must be the pinned one
	if bp, err := v.expectedProfile(); err != nil {
		return nil, "", err
	} else if !reflect.DeepEqual(bp, v.Backend.Profile()) {
		return nil, "", errors.New("judge v2: the actual judge backend profile differs from the profile the pinned settings produce")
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
	want, err := v.wantDescriptor(msha, ssha)
	if err != nil {
		unlock()
		return nil, err
	}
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
	tasks, err := v.expectedTasks(items)
	if err != nil {
		return RunReport{}, err
	}
	// v2 is strict: a journaled task must carry exactly the expected identity (the generic Exec
	// tolerates an empty one, which would let identity-free v1 judgments resume as v2 work).
	views, err := ReadTasks(ex.Dir)
	if err != nil {
		return RunReport{}, err
	}
	for _, t := range tasks {
		if tv, ok := views[t.ID]; ok && tv.Identity != t.Identity {
			return RunReport{}, errors.New("judge v2: a journal task lacks or differs from the expected v2 request identity")
		}
	}
	j, err := OpenJournal(ex.Dir)
	if err != nil {
		return RunReport{}, err
	}
	defer j.Close()
	return ex.Run(ctx, j, tasks)
}

// expectedProfile is the judge backend profile the pinned settings produce, derived from the
// verified settings bytes and the adapter pins alone: no backend, no process, no credentials.
func (v *JudgeV2) expectedProfile() (runner.Profile, error) {
	st, err := runnerconfig.Parse(v.Parent.Settings[v.M.ProfileID])
	if err != nil {
		return runner.Profile{}, fmt.Errorf("judge v2: judge profile settings: %w", err)
	}
	bp, err := runnerconfig.ClaudeCLIProfile(st)
	if err != nil {
		return runner.Profile{}, fmt.Errorf("judge v2: judge profile: %w", err)
	}
	return bp, nil
}

// expectedTasks is the single construction of the v2 call tasks (and so of every request/task
// identity). Run executes exactly these tasks; the read-only evidence check compares the journal
// with exactly these identities.
func (v *JudgeV2) expectedTasks(items []v2Item) ([]CallTask, error) {
	prof, err := v.Parent.profile(v.M.ProfileID)
	if err != nil {
		return nil, err
	}
	bp, err := v.expectedProfile()
	if err != nil {
		return nil, err
	}
	var tasks []CallTask
	for _, it := range items {
		req, ident, err := JudgeCallRequestV2(it.Req)
		if err != nil {
			return nil, err
		}
		probe := req
		probe.AttemptID = "identity"
		fp, err := runner.Fingerprint(probe, bp)
		if err != nil {
			return nil, err
		}
		if ident, err = artifact.HashArray("lme-judge-task/3", ident, v.M.IdentitySHA256, prof.ID, prof.ProfileSHA256, fp, it.Entry.ParentAttemptID, it.Entry.HypothesisSHA256); err != nil {
			return nil, err
		}
		tasks = append(tasks, CallTask{ID: it.Blind, Identity: ident, Req: req, Accept: JudgeV2Accept, RetryOn: JudgeV2RetryOn, MaxAttempts: v.M.MaxAttempts})
	}
	return tasks, nil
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
