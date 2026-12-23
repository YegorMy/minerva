package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/YegorMy/minerva/model"
)

func heldPolicy() error { return reasoned(model.ErrConflict, model.ReasonHeldPolicyDisabled) }

// emptyForm: the one replacement shape 3a accepts, the valid empty window.
func emptyForm(p model.ApplyPlan) bool {
	return p.Kind == model.PlanReplacement && len(p.Outputs) == 1 && len(p.Members) == 0 && len(p.Retire) == 0 && len(p.Uninstall) == 0 && p.OwnershipVersion == 0
}

func staticShape(p model.ApplyPlan) error {
	switch p.Kind {
	case model.PlanItem, model.PlanGroup:
		if len(p.Retire) != 0 || len(p.Uninstall) != 0 || p.OwnershipVersion != 0 {
			return heldPolicy()
		}
	case model.PlanReplacement:
		if !emptyForm(p) {
			return heldPolicy()
		}
	default:
		return model.ErrInvalid
	}
	if len(p.Outputs) != 1 || len(p.Sources) != 1 {
		return model.ErrInvalid
	}
	return nil
}

// staticBoundsTx proves, inside the transaction, that this apply is the first installation of its
// window in a conversation that knows only this configuration, and that the source did not change
// since the first installation. Nothing is written.
func (s *Store) staticBoundsTx(ctx context.Context, c querier, p model.ApplyPlan, we model.WorkEpoch) error {
	src := p.Sources[0]
	rows, err := c.QueryContext(ctx, "SELECT config_id,work_key,epoch FROM extraction_window_install WHERE space_id=? AND principal=? AND conversation_id=?",
		p.SpaceID, p.Principal, src.ConversationID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cfg, wk string
		var ep int64
		if err := rows.Scan(&cfg, &wk, &ep); err != nil {
			return err
		}
		if cfg != p.ConfigID {
			return heldPolicy() // an installation under another configuration, whatever its windows
		}
		if wk == we.WorkKey && (ep != we.Epoch || p.Kind == model.PlanReplacement) {
			return heldPolicy() // a second installation of the same window
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var first string
	err = c.QueryRowContext(ctx, "SELECT first_source_digest FROM extraction_lineage WHERE space_id=? AND principal=? AND conversation_id=?",
		p.SpaceID, p.Principal, src.ConversationID).Scan(&first)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case first != src.SourceDigest:
		return heldPolicy()
	}
	return nil
}

func sameMembers(a, b []model.PlanMember) bool {
	ca := model.ApplyPlan{Members: a}.Canonical().Members
	cb := model.ApplyPlan{Members: b}.Canonical().Members
	x, _ := json.Marshal(ca)
	y, _ := json.Marshal(cb)
	return bytes.Equal(x, y)
}

// storedUnitsTx reads the stored mapping of the selected output (authorized, AND deps, not
// deleted) and lays out its units.
func (s *Store) storedUnitsTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch, outputSHA string) ([]model.ApplyUnit, error) {
	m, ok, err := loadMappingRow(ctx, c, we, outputSHA, "")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, reasoned(model.ErrConflict, model.ReasonRequestConflict) // nothing mapped for this output
	}
	if m.Outcome == "all_rejected" {
		return nil, reasoned(model.ErrConflict, model.ReasonAllItemsRejected)
	}
	body, err := s.readArtifactTx(ctx, c, auth, m.BodySHA256, model.EpochRoot(we))
	if err != nil {
		return nil, err
	}
	mb, err := storedMappingBody(body)
	if err != nil {
		return nil, err
	}
	if mb.Outcome != m.Outcome {
		return nil, model.ErrConflict
	}
	us, err := model.LayoutUnits(we, outputSHA, mb)
	if err != nil {
		return nil, reasoned(model.ErrConflict, model.ReasonRequestConflict)
	}
	return us, nil
}

// jobPolicyTx requires the pinned configuration of the job to carry an ApplyPolicy this
// implementation supports. The pinned config_json is read, never an external config.
func jobPolicyTx(ctx context.Context, c querier, jobID string) error {
	var cfgJSON string
	if err := c.QueryRowContext(ctx, "SELECT config_json FROM extraction_jobs WHERE id=?", jobID).Scan(&cfgJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return err
	}
	var cfg model.ExtractionConfig
	if json.Unmarshal([]byte(cfgJSON), &cfg) != nil || cfg.ApplyPolicy != model.ApplyPolicyVersion {
		return heldPolicy()
	}
	return nil
}

// applyJobTx proves, in the caller's transaction, that the job exists, is the caller's, matches
// the configuration of the work and that the work belongs to the job (a task row, registered by
// EnsureWork) and to its scope. It writes nothing.
func (s *Store) applyJobTx(ctx context.Context, c querier, auth model.Auth, jobID, workKey string) (jobRow, workRow, error) {
	job, err := s.authJob(ctx, c, auth, jobID, true)
	if err != nil {
		return job, workRow{}, err
	}
	work, err := loadWork(ctx, c, workKey)
	if err != nil {
		return job, work, err
	}
	if work.Principal != job.Principal || work.Space != job.Space {
		return job, work, model.ErrDenied
	}
	if work.ConfigID != job.ConfigID {
		return job, work, reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if ok, err := taskExists(ctx, c, job.ID, workKey); err != nil {
		return job, work, err
	} else if !ok {
		return job, work, model.ErrDenied
	}
	var scopeJSON string
	if err := c.QueryRowContext(ctx, "SELECT scope_json FROM extraction_jobs WHERE id=?", job.ID).Scan(&scopeJSON); err != nil {
		return job, work, err
	}
	var scope []string
	if json.Unmarshal([]byte(scopeJSON), &scope) != nil {
		return job, work, model.ErrConflict
	}
	if len(scope) > 0 {
		in := false
		for _, sc := range scope {
			if sc == work.Conversation {
				in = true
			}
		}
		if !in {
			return job, work, model.ErrDenied
		}
	}
	return job, work, nil
}

// VerifyApplyJob is the read-only job check of a window before any unit is driven.
func (s *Store) VerifyApplyJob(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch) error {
	if err := we.Validate(); err != nil {
		return err
	}
	return s.snapshot(ctx, func(c querier) error {
		_, _, err := s.applyJobTx(ctx, c, auth, jobID, we.WorkKey)
		return err
	})
}

// checkLayoutTx requires the persisted unit rows of the window to equal the authoritative layout
// of the stored mapping exactly. A missing row is never read as "already done".
func (s *Store) checkLayoutTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch, outputSHA string) error {
	us, err := s.storedUnitsTx(ctx, c, auth, we, outputSHA)
	if err != nil {
		return err
	}
	rows, err := c.QueryContext(ctx, "SELECT unit_ix,unit_id,output_sha FROM extraction_window_units WHERE work_key=? AND epoch=? ORDER BY unit_ix", we.WorkKey, we.Epoch)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var ix int
		var id, sha string
		if err := rows.Scan(&ix, &id, &sha); err != nil {
			return err
		}
		if i >= len(us) || us[i].Ix != ix || us[i].UnitID != id || sha != outputSHA {
			return partial()
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i != len(us) {
		return partial()
	}
	return nil
}

func (s *Store) RecordApplyIntent(ctx context.Context, auth model.Auth, in model.ApplyIntent) (model.ApplyRecord, error) {
	var zero model.ApplyRecord
	if auth.Principal != in.Plan.Principal {
		return zero, model.ErrDenied
	}
	if err := in.Plan.Validate(); err != nil {
		return zero, err
	}
	p := in.Plan.Canonical()
	if err := in.Guard.CheckCompatible(p); err != nil {
		return zero, err
	}
	if err := staticShape(p); err != nil {
		return zero, err
	}
	if err := model.CheckWorkFences(in.WorkFences, p.Outputs); err != nil {
		return zero, err
	}
	applyID := model.ApplyID(p)
	var out model.ApplyRecord
	err := s.txn(ctx, "apply_intent", func(c querier) error {
		job, work, err := s.applyJobTx(ctx, c, auth, in.JobID, p.Outputs[0].WorkKey)
		if err != nil {
			return err
		}
		if job.Space != p.SpaceID {
			return model.ErrDenied
		}
		if job.ConfigID != p.ConfigID {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		if err := jobPolicyTx(ctx, c, job.ID); err != nil {
			return err
		}
		if ex, err := loadApplyRow(ctx, c, applyID); err == nil {
			if ex.Principal != auth.Principal {
				return model.ErrDenied
			}
			if ex.GuardSHA != in.Guard.SHA256() {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict) // the intent is immutable
			}
			out, err = ex.record()
			return err
		} else if !errors.Is(err, model.ErrNotFound) {
			return err
		}
		o := p.Outputs[0]
		we := model.WorkEpoch{WorkKey: o.WorkKey, Epoch: o.Epoch}
		if work.Principal != job.Principal || work.Space != job.Space || work.ConfigID != p.ConfigID || work.Conversation != p.Sources[0].ConversationID {
			return model.ErrDenied
		}
		if o.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		ep, err := loadEpoch(ctx, c, o.WorkKey, o.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedSHA == "" || ep.SelectedSHA != o.OutputSHA256 {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict)
		}
		var stored model.JobGuard
		if json.Unmarshal([]byte(ep.GuardJSON), &stored) != nil || stored.SHA256() != in.Guard.Parts[0].SHA256() {
			return stale(model.ReasonGuardSetChanged)
		}
		if err := s.staticBoundsTx(ctx, c, p, we); err != nil {
			return err
		}
		us, err := s.storedUnitsTx(ctx, c, auth, we, o.OutputSHA256)
		if err != nil {
			return err
		}
		ix := -1
		for _, u := range us {
			if sameMembers(u.Members, p.Members) {
				ix = u.Ix
				break
			}
		}
		if ix < 0 {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict) // not exactly one unit of the stored mapping
		}
		if err := planUnitsTx(ctx, c, we, o.OutputSHA256, us); err != nil {
			return err
		}
		var bound, ustate string
		if err := c.QueryRowContext(ctx, "SELECT apply_id,state FROM extraction_window_units WHERE work_key=? AND epoch=? AND unit_ix=?", we.WorkKey, we.Epoch, ix).Scan(&bound, &ustate); err != nil {
			return err
		}
		if bound != "" {
			if ustate == "committed" {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			return reasoned(model.ErrConflict, model.ReasonHeldInstallationIncomplete)
		}
		planBytes := p.CanonicalJSON()
		blob := model.ArtifactBlob{SHA256: shaHex(planBytes), SpaceID: p.SpaceID, Principal: p.Principal, Kind: artifactApplyPlan, Body: planBytes}
		guardJSON, _ := json.Marshal(in.Guard)
		fences := append([]model.WorkFence(nil), in.WorkFences...)
		fencesJSON, _ := json.Marshal(fences)
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_applies(apply_id,space_id,principal,job_id,kind,plan_sha,plan_artifact,guard_sha,set_guard_sha,guard_json,work_fences_json,work_fences_sha,state,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, applyID, p.SpaceID, p.Principal, job.ID, p.Kind, p.SHA256(), blob.SHA256, in.Guard.SHA256(), in.Guard.Set.SHA256(),
			string(guardJSON), string(fencesJSON), model.WorkFencesSHA256(fences), model.ApplyIntended, ts(time.Now())); err != nil {
			return err
		}
		if err := s.putPlanArtifactTx(ctx, c, auth, blob, model.ArtifactRoot{Kind: "apply", ID: applyID}); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_window_units SET apply_id=? WHERE work_key=? AND epoch=? AND unit_ix=? AND apply_id=''", applyID, we.WorkKey, we.Epoch, ix); err != nil {
			return err
		}
		row, err := loadApplyRow(ctx, c, applyID)
		if err != nil {
			return err
		}
		out, err = row.record()
		return err
	})
	if err != nil {
		return zero, err
	}
	return out, nil
}

// planUnitsTx writes the unit layout of a window once; later calls must find the same layout.
func planUnitsTx(ctx context.Context, c querier, we model.WorkEpoch, outputSHA string, us []model.ApplyUnit) error {
	rows, err := c.QueryContext(ctx, "SELECT unit_ix,unit_id,output_sha FROM extraction_window_units WHERE work_key=? AND epoch=? ORDER BY unit_ix", we.WorkKey, we.Epoch)
	if err != nil {
		return err
	}
	var have []model.ApplyUnit
	for rows.Next() {
		var u model.ApplyUnit
		var sha string
		if err := rows.Scan(&u.Ix, &u.UnitID, &sha); err != nil {
			rows.Close()
			return err
		}
		if sha != outputSHA {
			rows.Close()
			return model.ErrConflict
		}
		have = append(have, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(have) == 0 {
		for _, u := range us {
			if _, err := c.ExecContext(ctx, "INSERT INTO extraction_window_units(work_key,epoch,output_sha,unit_ix,unit_id,apply_id,state) VALUES(?,?,?,?,?,'','planned')",
				we.WorkKey, we.Epoch, outputSHA, u.Ix, u.UnitID); err != nil {
				return err
			}
		}
		return nil
	}
	if len(have) != len(us) {
		return model.ErrConflict
	}
	for i := range us {
		if have[i].Ix != us[i].Ix || have[i].UnitID != us[i].UnitID {
			return model.ErrConflict
		}
	}
	return nil
}

// putPlanArtifactTx stores the apply_plan artifact under its apply root. Its dependency closure
// is the union of the guard closures of all plan outputs, recomputed here: a caller can neither
// narrow nor widen it.
func (s *Store) putPlanArtifactTx(ctx context.Context, c querier, auth model.Auth, b model.ArtifactBlob, root model.ArtifactRoot) error {
	if !isHex64(b.SHA256) || shaHex(b.Body) != b.SHA256 || b.Kind != artifactApplyPlan || root.Kind != "apply" {
		return model.ErrInvalid
	}
	var p model.ApplyPlan
	if json.Unmarshal(b.Body, &p) != nil || model.ApplyID(p) != root.ID || p.SpaceID != b.SpaceID || p.Principal != b.Principal {
		return model.ErrInvalid
	}
	if b.Principal != auth.Principal {
		return model.ErrDenied
	}
	if err := s.authorizeSpace(ctx, auth, b.SpaceID, true, b.SHA256); err != nil {
		return err
	}
	var ids []string
	for _, o := range p.Outputs {
		ep, err := loadEpoch(ctx, c, o.WorkKey, o.Epoch)
		if err != nil {
			return err
		}
		if ep.GuardJSON == "" {
			return model.ErrConflict
		}
		cl, err := guardClosure(ep.GuardJSON)
		if err != nil {
			return err
		}
		ids = append(ids, cl...)
	}
	ids = sortedUnique(ids)
	b.SourceDeps = nil
	for _, id := range ids {
		b.SourceDeps = append(b.SourceDeps, model.ArtifactRoot{Kind: "source_event", ID: id})
	}
	if err := s.checkDepEventsTx(ctx, c, auth, b.SpaceID, ids); err != nil {
		return err
	}
	return insertArtifactTx(ctx, c, b, root)
}
