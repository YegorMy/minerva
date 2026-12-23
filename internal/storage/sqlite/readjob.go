package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/money"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/storage"
)

// ReadJobSnapshot reads everything `extract status` reports in ONE authorized read transaction:
// the job, every window of the job (work identity, current-epoch outcome, installation, item
// dispositions and time-precision aggregates from the authorized mapping body), source-level
// statuses of the scope (a conversation may have no work at all) and the ledger totals.
// No mapping body member, Statement or text leaves this function.
func (s *ReadStore) ReadJobSnapshot(ctx context.Context, auth model.Auth, jobID string) (report.JobSnapshot, error) {
	ctx = storage.WithSourceReuse(ctx)
	var snap report.JobSnapshot
	snap.SchemaVersion = s.version
	err := s.ReadTx(ctx, func(tx *sql.Tx) error {
		st := s.st
		job, err := st.loadJobTx(ctx, tx, auth, jobID)
		if err != nil {
			return err
		}
		snap.Job = job
		rows, err := tx.QueryContext(ctx, `SELECT w.work_key FROM extraction_tasks t JOIN extraction_work w ON w.work_key=t.work_key WHERE t.job_id=? ORDER BY w.conversation_id,w.ordinal,w.work_key`, jobID)
		if err != nil {
			return err
		}
		var keys []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		withWork := map[string]bool{}
		inJob := map[string]bool{}
		for _, k := range keys {
			inJob[k] = true
			w, err := loadWork(ctx, tx, k)
			if err != nil {
				return err
			}
			withWork[w.Conversation] = true
			we := model.WorkEpoch{WorkKey: k, Epoch: w.CurrentEpoch}
			ws := report.WindowSnapshot{Work: w.record()}
			atts, err := attemptsOf(ctx, tx, k, we.Epoch)
			if err != nil {
				return err
			}
			if len(atts) >= 2 && atts[0].JobID == jobID && atts[1].JobID == jobID && atts[0].N == 1 && atts[1].N == 2 && atts[0].Status == "unknown" && atts[0].ErrorCode == string(runner.CodeTransport) {
				ws.TransportRetries = 1
			}
			if ws.Outcome, err = st.outcomeTx(ctx, tx, auth, we); err != nil {
				return err
			}
			inst, err := st.installViewTx(ctx, tx, auth, we)
			if err != nil {
				return err
			}
			if len(inst.Units) > 0 || inst.Install != "" {
				v := &report.InstallView{Install: inst.Install, Outcome: inst.Outcome, Complete: inst.Complete, UnitsTotal: len(inst.Units)}
				for _, u := range inst.Units {
					if u.State == "committed" {
						v.UnitsCommitted++
					}
				}
				ws.Install = v
			}
			if ws.Outcome.Mapping != nil && ws.Outcome.BodyAvailable {
				raw, err := st.readArtifactTx(ctx, tx, auth, ws.Outcome.Mapping.BodySHA256, model.EpochRoot(we))
				switch {
				case err == nil:
					body, derr := model.DecodeMappingBody(raw)
					if derr != nil {
						return derr
					}
					ws.Items, ws.Evidence = report.CountDispositions(body.Dispositions)
					ws.Precision = &report.PrecisionAggregates{ValidFrom: map[string]int{}, OccurredAt: map[string]int{}}
					for _, m := range body.Members {
						ws.Precision.ValidFrom[precisionName(m.Member.Write.ValidFromPrecision)]++
						ws.Precision.OccurredAt[precisionName(m.Member.Write.OccurredAtPrecision)]++
					}
				case errors.Is(err, model.ErrDenied), errors.Is(err, model.ErrDeleted):
					// body unavailable: a hole, never a zero distribution
				default:
					return err
				}
			}
			snap.Windows = append(snap.Windows, ws)
		}
		for _, conv := range job.Scope {
			// the job's own planned windows are the denominator: planned without work is a hole
			prows, err := tx.QueryContext(ctx, "SELECT window_key FROM extraction_job_plan WHERE job_id=? AND conversation_id=? ORDER BY ordinal,window_key", jobID, conv)
			if err != nil {
				return err
			}
			var plan []string
			for prows.Next() {
				var wk string
				if err := prows.Scan(&wk); err != nil {
					prows.Close()
					return err
				}
				plan = append(plan, wk)
			}
			prows.Close()
			if err := prows.Err(); err != nil {
				return err
			}
			// no durable plan (a job created before migration 010): the denominator is unknown, so
			// existing work never proves completeness. The plan is not inferred from other jobs.
			noReason := reasonWindowNotStarted
			if len(plan) == 0 && withWork[conv] {
				withWork[conv] = false
				noReason = reasonPlanUnknown
			}
			for _, wk := range plan {
				key := model.WorkKey(job.SpaceID, job.Principal, conv, model.WindowKey(wk), job.ConfigID)
				if !inJob[key] {
					snap.Unstarted = append(snap.Unstarted, report.UnstartedWindow{ConversationID: conv, WindowKey: wk, WorkKey: key})
					withWork[conv] = true // the plan is known: not a source-level "no work" hole
				}
			}
			var src, probe, reason string
			err = tx.QueryRowContext(ctx, "SELECT source_status,last_probe_status,last_probe_reason FROM extraction_progress WHERE space_id=? AND principal=? AND conversation_id=?", job.SpaceID, job.Principal, conv).Scan(&src, &probe, &reason)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if !withWork[conv] {
					snap.Sources = append(snap.Sources, report.SourceHole{ConversationID: conv, Status: model.ReadUnavailable, Reason: noReason})
				}
				continue
			case err != nil:
				return err
			}
			status := model.ReadStatus(src)
			if status == model.ReadOK && probe != "" && model.ReadStatus(probe) != model.ReadOK {
				status = model.ReadStatus(probe)
			}
			switch {
			case status != model.ReadOK:
				snap.Sources = append(snap.Sources, report.SourceHole{ConversationID: conv, Status: status, Reason: model.ReasonCode(reason)})
			case !withWork[conv]:
				snap.Sources = append(snap.Sources, report.SourceHole{ConversationID: conv, Status: model.ReadUnavailable, Reason: noReason})
			}
		}
		sort.Slice(snap.Sources, func(i, j int) bool { return snap.Sources[i].ConversationID < snap.Sources[j].ConversationID })
		if snap.Ledger, err = money.Totals(ctx, tx, job.LedgerID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return report.JobSnapshot{}, err
	}
	return snap, nil
}

func precisionName(p model.TimePrecision) string {
	if p == "" {
		return "unknown"
	}
	return string(p)
}

// reasonWindowNotStarted marks a scope conversation that has no work yet (status only; it is
// not a stored reason code).
const reasonWindowNotStarted model.ReasonCode = "window_not_started"

// reasonPlanUnknown marks a scope conversation whose job has no durable window plan (a job
// created before the plan was stored): its denominator is unknown, never assumed complete.
const reasonPlanUnknown model.ReasonCode = "plan_unknown"
