package answerexec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/harness"
	"github.com/YegorMy/minerva/runner"
)

// PlanTask is the hashed identity of one planned case. The question and the packed memory
// are bound by hash only; their text is never stored in the run directory.
type PlanTask struct {
	CaseID                 string   `json:"case_id"`
	Arm                    string   `json:"arm"`
	ReplicateID            string   `json:"replicate_id"`
	QuestionSHA256         string   `json:"question_sha256"`
	PayloadSHA256          string   `json:"payload_sha256"`
	ContextIDs             []string `json:"context_ids"`
	SnapshotID             string   `json:"snapshot_id"`
	SnapshotSourceSHA256   string   `json:"snapshot_source_sha256"`
	SnapshotManifestSHA256 string   `json:"snapshot_manifest_sha256"`
	Fingerprint            string   `json:"fingerprint"` // runner fingerprint of the prepared request under the pinned profile
	RequestSHA256          string   `json:"request_sha256"`
}

// Plan is ANSWER-PLAN.json: every planned Key in order (the frozen denominator).
type Plan struct {
	Schema string     `json:"schema"`
	Tasks  []PlanTask `json:"tasks"`
}

// RunFile is the immutable ANSWER-RUN.json.
type RunFile struct {
	FinancialProtocol    string  `json:"financial_protocol,omitempty"`
	Schema               string  `json:"schema"`
	RunID                string  `json:"run_id"`
	FreezeSHA256         string  `json:"freeze_sha256"`
	Stage                string  `json:"stage"`
	PlanSHA256           string  `json:"plan_sha256"`
	SettingsSHA256       string  `json:"settings_sha256"`
	ProfileSHA256        string  `json:"profile_sha256"`
	PriceTableSHA256     string  `json:"price_table_sha256"`
	PriceKey             string  `json:"price_key"`
	InstructionsSHA256   string  `json:"instructions_sha256"`
	SchemaSHA256         string  `json:"schema_sha256"`
	LedgerPath           string  `json:"ledger_path,omitempty"`
	CeilingUSD           string  `json:"ceiling_usd"`
	SubscriptionMaxCalls int     `json:"subscription_max_calls"`
	MaxAttempts          int     `json:"max_attempts"`
	TimeoutMS            int64   `json:"timeout_ms"`
	Concurrency          int     `json:"concurrency"`
	BackoffMS            []int64 `json:"backoff_ms"` // effective schedule (nil option = defaults)
}

func (r RunFile) validate() error {
	if r.Schema != RunSchema || r.RunID == "" || r.Stage == "" || r.PriceKey == "" || r.MaxAttempts < 1 || r.TimeoutMS <= 0 || r.Concurrency < 1 || len(r.BackoffMS) == 0 ||
		!artifact.IsSHA256(r.FreezeSHA256) || !artifact.IsSHA256(r.PlanSHA256) || !artifact.IsSHA256(r.SettingsSHA256) ||
		!artifact.IsSHA256(r.ProfileSHA256) || !artifact.IsSHA256(r.PriceTableSHA256) || !artifact.IsSHA256(r.InstructionsSHA256) ||
		!artifact.IsSHA256(r.SchemaSHA256) {
		return fmt.Errorf("%w: bad answer run descriptor", artifact.ErrFormat)
	}
	return nil
}

func (p Plan) validate() error {
	if p.Schema != PlanSchema || len(p.Tasks) == 0 {
		return fmt.Errorf("%w: bad answer plan", artifact.ErrFormat)
	}
	seen := map[harness.CaseKey]bool{}
	for _, t := range p.Tasks {
		k := harness.CaseKey{CaseID: t.CaseID, Arm: t.Arm, ReplicateID: t.ReplicateID}
		if t.CaseID == "" || t.Arm == "" || t.ReplicateID == "" || seen[k] || !artifact.IsSHA256(t.QuestionSHA256) ||
			!artifact.IsSHA256(t.PayloadSHA256) || !artifact.IsSHA256(t.Fingerprint) || !artifact.IsSHA256(t.RequestSHA256) || !artifact.IsSHA256(t.SnapshotSourceSHA256) ||
			!artifact.IsSHA256(t.SnapshotManifestSHA256) || t.SnapshotID == "" || t.ContextIDs == nil {
			return fmt.Errorf("%w: bad or duplicate plan task", artifact.ErrFormat)
		}
		seen[k] = true
	}
	return nil
}

func (t PlanTask) key() harness.CaseKey {
	return harness.CaseKey{CaseID: t.CaseID, Arm: t.Arm, ReplicateID: t.ReplicateID}
}

// taskID derives the stable task identity of a planned case.
func taskID(runID, planSHA string, t PlanTask) (string, error) {
	return artifact.HashArray("e1-answer-task/1", runID, planSHA, t.CaseID, t.Arm, t.ReplicateID, t.QuestionSHA256, t.PayloadSHA256, t.Fingerprint)
}

func attemptID(task string, n int) (string, error) {
	return artifact.HashArray("e1-answer-attempt/1", task, n)
}

// buildPlan prepares every task once (nothing is dispatched), so a task that cannot be
// prepared fails the whole invocation before any call, and computes the plan identity.
func buildPlan(tasks []Task, profile runner.Profile) (Plan, error) {
	p := Plan{Schema: PlanSchema}
	for i, t := range tasks {
		if t.Current == nil || t.Key.CaseID == "" || t.Key.Arm == "" || t.Key.ReplicateID == "" {
			return p, fmt.Errorf("answerexec: task %d has no key or snapshot", i)
		}
		prep, err := harness.PrepareAnswer(harness.AnswerOptions{TaskID: "plan", AttemptID: "plan", Question: t.Question, Packed: t.Packed,
			Profile: profile, Current: t.Current, ContextIDs: t.ContextIDs})
		if err != nil {
			return p, fmt.Errorf("answerexec: task %d (%s/%s/%s) cannot be prepared: %w", i, t.Key.CaseID, t.Key.Arm, t.Key.ReplicateID, err)
		}
		req := prep.Request()
		fp, err := runner.Fingerprint(req, profile)
		if err != nil {
			return p, err
		}
		ctxs := append([]string{}, t.ContextIDs...)
		p.Tasks = append(p.Tasks, PlanTask{CaseID: t.Key.CaseID, Arm: t.Key.Arm, ReplicateID: t.Key.ReplicateID,
			QuestionSHA256: artifact.SHA256Hex([]byte(t.Question)), PayloadSHA256: prep.PayloadSHA256(), ContextIDs: ctxs,
			SnapshotID: t.Current.ID(), SnapshotSourceSHA256: t.Current.SourceSHA256(), SnapshotManifestSHA256: t.Current.ManifestSHA256(), Fingerprint: fp, RequestSHA256: requestSHA(req)})
	}
	return p, p.validate()
}

func profileSHA(p runner.Profile) (string, error) {
	b, err := artifact.Marshal(p)
	return artifact.SHA256Hex(b), err
}

// writeOrCheckRun creates RUN and PLAN on first use, else requires both to equal want.
func writeOrCheckRun(dir string, want RunFile, planBytes []byte) error {
	if _, err := os.Lstat(filepath.Join(dir, RunName)); err != nil {
		if !errors.Is(err, errNotExist) {
			return err
		}
		if _, jerr := os.Lstat(filepath.Join(dir, JournalName)); jerr == nil {
			return fmt.Errorf("%w: run directory has a journal but no descriptor", artifact.ErrFormat)
		}
		b, err := artifact.Marshal(want)
		if err != nil {
			return err
		}
		if err := artifact.WriteFileSync(filepath.Join(dir, PlanName), planBytes); err != nil {
			return err
		}
		return artifact.WriteFileSync(filepath.Join(dir, RunName), b)
	}
	have, err := readRun(dir, defaultLimits)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(have, want) {
		return fmt.Errorf("%w: %w", ErrPlanMismatch, artifact.ErrFormat)
	}
	stored, err := artifact.ReadInside(dir, PlanName, defaultLimits.PlanBytes)
	if err != nil {
		return err
	}
	if artifact.SHA256Hex(stored) != want.PlanSHA256 || artifact.SHA256Hex(stored) != artifact.SHA256Hex(planBytes) {
		return fmt.Errorf("%w: plan file differs: %w", ErrPlanMismatch, artifact.ErrFormat)
	}
	return nil
}

// requestSHA identifies the model-visible request (instructions, input, schema), not the attempt.
func requestSHA(req runner.Request) string {
	h, _ := artifact.HashArray("e1-answer-request/1", artifact.SHA256Hex([]byte(req.Instructions)), artifact.SHA256Hex([]byte(req.Input)), artifact.SHA256Hex(req.Schema))
	return h
}

// checkJournal binds every started and finished row to the run and plan: key, task id,
// attempt ordinal and id, fingerprint, request, payload and config hashes, provider, model and
// price-table hash. It is read-only and shared by Run (before any repair or dispatch), Results
// and VerifiedResults.
func checkJournal(run RunFile, plan Plan, st *journalState) error {
	bad := func(what string) error {
		return fmt.Errorf("%w: journal row differs from the run: %s", artifact.ErrFormat, what)
	}
	provider, model, _ := strings.Cut(run.PriceKey, "/")
	byTask := map[string]PlanTask{}
	for _, pt := range plan.Tasks {
		tid, err := taskID(run.RunID, run.PlanSHA256, pt)
		if err != nil {
			return err
		}
		byTask[tid] = pt
	}
	for tid, ts := range st.tasks {
		pt, ok := byTask[tid]
		if !ok {
			return bad("task not in the plan")
		}
		for i, s := range ts.started {
			aid, err := attemptID(tid, i)
			if err != nil {
				return err
			}
			if s.TaskID != tid || s.AttemptID != aid || s.CaseID != pt.CaseID || s.Arm != pt.Arm || s.ReplicateID != pt.ReplicateID {
				return bad("task or attempt identity")
			}
			if s.Fingerprint != pt.Fingerprint || s.RequestSHA256 != pt.RequestSHA256 || s.PayloadSHA256 != pt.PayloadSHA256 || s.ConfigSHA256 != run.SettingsSHA256 {
				return bad("fingerprint, request, payload or config hash")
			}
			if f, done := ts.finished[aid]; done {
				if f.Provider != provider || f.Model != model || f.Cost.PriceTableSHA256 != run.PriceTableSHA256 {
					return bad("provider, model or price table")
				}
			}
		}
	}
	return nil
}
