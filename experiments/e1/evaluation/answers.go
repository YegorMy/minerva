package evaluation

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/answerexec"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/harness"
)

func AnswerOptions(l *Loaded, p *Plan, dir string) answerexec.Options {
	m := l.Manifest
	o := answerexec.Options{FinancialProtocol: m.FinancialProtocol, RunDir: filepath.Join(dir, "answers"), FreezeSHA256: l.SHA256, Stage: "e1-synth-answers", RunnerSettings: l.AnswerSettings, ExpectedProfile: m.AnswerProfile, PriceTable: l.PriceBytes, PriceKey: m.PriceKey, CeilingUSD: m.CeilingUSD, MaxAttempts: m.AnswerMaxAttempts, Timeout: time.Duration(m.AnswerTimeoutMS) * time.Millisecond, Concurrency: m.AnswerConcurrency}
	if m.FinancialProtocol == "" {
		o.LedgerPath = resolve(l.Dir, m.LedgerPath)
	}
	for _, n := range m.AnswerBackoffMS {
		o.Backoff = append(o.Backoff, time.Duration(n)*time.Millisecond)
	}
	for _, row := range p.Rows {
		if row.Status != "ready" {
			continue
		}
		c := l.Cases[row.Key.CaseID]
		o.Tasks = append(o.Tasks, answerexec.Task{Key: row.Key, Question: c.Question, Packed: row.Retrieval.Packed, ContextIDs: c.ContextIDs, Current: l.Snapshots[c.SnapshotID]})
	}
	return o
}

func RunAnswers(ctx context.Context, l *Loaded, dir, expectedReceiptSHA256 string, allowHosted bool) (*answerexec.Report, error) {
	p, err := ReadPlan(l, dir, expectedReceiptSHA256)
	if err != nil {
		return nil, err
	}
	o := AnswerOptions(l, p, dir)
	o.AllowHosted = allowHosted
	if len(o.Tasks) == 0 {
		return &answerexec.Report{}, nil
	}
	return answerexec.Run(ctx, o)
}

// ReviewResults joins validated answers back onto the full frozen denominator.
// No result directory means genuinely unrun, not an empty successful answer.
func ReviewResults(l *Loaded, dir, expectedReceiptSHA256 string) ([]ReviewAnswer, error) {
	p, err := ReadPlan(l, dir, expectedReceiptSHA256)
	if err != nil {
		return nil, err
	}
	o := AnswerOptions(l, p, dir)
	byKey := map[harness.CaseKey]answerexec.Result{}
	if len(o.Tasks) > 0 {
		_, statErr := os.Lstat(o.RunDir)
		if statErr == nil {
			rows, e := answerexec.VerifiedResults(o)
			if e != nil {
				return nil, e
			}
			for _, r := range rows {
				byKey[r.Key] = r
			}
		} else if !os.IsNotExist(statErr) {
			return nil, statErr
		}
	}
	rows := make([]ReviewAnswer, 0, len(p.Rows))
	for _, row := range p.Rows {
		r := ReviewAnswer{Key: row.Key, Status: "unrun", ProtocolErrorsByClass: map[string]int{}}
		if row.Status == "error" {
			r.Status = "error"
			r.ErrorClass = row.ErrorClass
		} else if a, ok := byKey[row.Key]; ok {
			r.ErrorClass = a.ErrorClass
			r.ProtocolErrors = a.ProtocolErrors
			r.ProtocolErrorsByClass = a.ProtocolErrorsByClass
			switch a.Status {
			case answerexec.StatusAccepted:
				r.Status = "accepted"
				r.Answer = a.Answer
			case answerexec.StatusUnrun:
				r.Status = "unrun"
			default:
				r.Status = "error"
			}
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// VerifyExecutable checks the real binary before any model-bearing CLI command.
// Offline inspect does not require a particular executable and never dispatches.
func VerifyExecutable(l *Loaded) error {
	info, ok := debug.ReadBuildInfo()
	if !ok || !verifyBuild(info, l.Manifest.Execution.SourceCommit) {
		return invalid()
	}
	path, err := os.Executable()
	if err != nil {
		return err
	}
	b, err := artifact.ReadFileLimited(path, 256<<20)
	if err != nil {
		return err
	}
	if artifact.SHA256Hex(b) != l.Manifest.Execution.BinarySHA256 {
		return invalid()
	}
	return nil
}

func verifyBuild(info *debug.BuildInfo, commit string) bool {
	settings := map[string]string{}
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	return settings["vcs.revision"] == commit && settings["vcs.modified"] == "false"
}
