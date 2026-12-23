package devrun

import (
	"context"
	"errors"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/attempt"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/longmemeval/judgespec"
	"github.com/YegorMy/minerva/experiments/longmemeval/static"
	"github.com/YegorMy/minerva/runner"
)

func (p *Plan) runJudges(ctx context.Context, db *rundb.DB, s stage, b runner.Backend, rows []static.JudgeRow, rep *Report, progress func(string, int)) error {
	if err := db.Lease(s.scope, "lme-dev", time.Hour, time.Now()); err != nil {
		return err
	}
	for i, row := range rows {
		if row.Request == nil {
			continue
		}
		req := *row.Request
		// PrepareJudges owns the blinded LME text/rubric. The API wrapper supplies its
		// enforceable token/input limits; the effective request is fingerprinted below.
		if len(req.Input)+len(req.Instructions)+len(req.Schema)+4096 > p.judgeLimits().MaxInputBytes {
			return errors.New("LME dev: judge input exceeds price bound")
		}
		req.Limits = p.judgeLimits()
		req.AttemptID = "identity"
		fp, err := runner.Fingerprint(req, b.Profile())
		if err != nil {
			return err
		}
		if err = db.AddTasks([]rundb.TaskSpec{{TaskID: req.TaskID, Kind: "lme-judge", Scope: s.scope, Cell: row.Parent.Task.Cell, QID: row.Parent.QID, RequestSHA: ident.SHA256(fp), State: rundb.StateUnrun}}); err != nil {
			return err
		}
		reserve, err := p.judgePrice.AnthropicReserve(b.Profile(), req)
		if err != nil {
			return err
		}
		err = attempt.RunTask(ctx, db, b, attempt.Task{TaskID: req.TaskID, RunnerFP: fp, ReservePico: reserve, Request: req}, attempt.Options{Timeout: 300 * time.Second,
			Classify: func(adm rundb.Admission, res runner.Result, runErr error) rundb.FinishIn {
				in := rundb.FinishIn{Status: string(rundb.StateUnknown), ErrorCode: string(res.ErrorCode)}
				switch {
				case runErr != nil:
					in.Status, in.CostKnown = string(rundb.StateFailed), true
				case res.Status == runner.StatusUnknown:
					return in
				case res.Status == runner.StatusCancelled && res.Usage.ProviderRequests != nil && *res.Usage.ProviderRequests == 0:
					in.Status, in.CostKnown = rundb.StatusCancelled, true
				default:
					in.CostPico, in.CostKnown = p.judgePrice.Cost(b.Profile(), res.Usage)
					in.Status = string(rundb.StateFailed)
					payload := res.Payload
					if env, ok := judgespec.ParseJudgeEnvelope(payload); ok && judgespec.ParseVerdict(env.Verdict) != judgespec.VerdictUnparsed {
						in.Status, in.ErrorCode = string(rundb.StateAccepted), ""
						in.OutputJSON, in.OutputSHA = string(payload), ident.HashBytes(payload)
					} else if res.Status == runner.StatusOK {
						in.Status, in.ErrorCode = string(rundb.StateProtocolError), "unparsed"
					}
				}
				return in
			}, Retry: func(adm rundb.Admission, in rundb.FinishIn) bool {
				return adm.N < 3 && judgespec.JudgeV2ProtocolFailure(in.ErrorCode)
			}, Backoff: func(n int) time.Duration { return time.Duration(n) * time.Second }})
		if err != nil {
			return err
		}
		if progress != nil {
			progress("judge", i+1)
		}
	}
	tasks, err := db.Tasks(s.scope)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		cr := rep.Cells[t.Cell]
		if t.State == rundb.StateAccepted {
			atts, err := db.Attempts(t.TaskID)
			if err != nil {
				return err
			}
			for _, at := range atts {
				if at.ID == t.SelectedAttemptID {
					env, _ := judgespec.ParseJudgeEnvelope([]byte(at.OutputJSON))
					if judgespec.ParseVerdict(env.Verdict) == judgespec.VerdictYes {
						cr.Correct++
					}
				}
			}
		} else {
			cr.NonFinal["judge_"+string(t.State)]++
		}
		rep.Cells[t.Cell] = cr
	}
	rep.JudgeMoney, err = db.Exposure(s.scope)
	return err
}
