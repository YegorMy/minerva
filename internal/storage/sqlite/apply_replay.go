package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
)

// replayApplyTx verifies a committed apply against its receipts and ownership rows and returns
// the stored receipts. It never writes and never fills a gap.
func (s *Store) replayApplyTx(ctx context.Context, c querier, auth model.Auth, r applyRow, p model.ApplyPlan) (model.GuardedApplyResult, error) {
	var zero model.GuardedApplyResult
	cp := p.Canonical()
	if len(p.Outputs) != 1 {
		return zero, partial()
	}
	we := model.WorkEpoch{WorkKey: p.Outputs[0].WorkKey, Epoch: p.Outputs[0].Epoch}
	var unitApply, unitState string
	if err := c.QueryRowContext(ctx, "SELECT apply_id,state FROM extraction_window_units WHERE work_key=? AND epoch=? AND apply_id=?", we.WorkKey, we.Epoch, r.ID).Scan(&unitApply, &unitState); err != nil || unitState != "committed" {
		return zero, partial()
	}
	var installs int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_window_install WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&installs); err != nil {
		return zero, err
	}
	if installs != 1 {
		return zero, partial()
	}
	if err := installConsistentTx(ctx, c, we, len(cp.Members) == 0); err != nil {
		return zero, err
	}
	if len(cp.Members) == 0 {
		if r.Outcome != model.OutcomeEmptyApplied {
			return zero, partial()
		}
		return model.GuardedApplyResult{Outcome: r.Outcome, Replayed: true}, nil
	}
	if r.Outcome != model.OutcomeApplied {
		return zero, partial()
	}
	ws, err := p.Materialize()
	if err != nil {
		return zero, err
	}
	refs := map[model.MemberKey]model.MemoryRef{}
	var receipts []model.MemberReceipt
	for i, m := range cp.Members {
		w := ws[i]
		if _, _, _, _, err := replayLookup(ctx, c, auth.Principal, w.RequestID); errors.Is(err, sql.ErrNoRows) {
			return zero, partial()
		} else if err != nil {
			return zero, err
		}
		for _, k := range m.SupersedesKeys {
			w.Supersedes = append(w.Supersedes, refs[k])
		}
		br, err := s.rememberTx(ctx, c, auth, w, rememberOpts{})
		if err != nil {
			if errors.Is(err, model.ErrConflict) && model.ReasonOf(err) == "" {
				return zero, partial() // digest differs: a damaged linkage
			}
			return zero, err
		}
		var id string
		var rev int64
		if err := c.QueryRowContext(ctx, "SELECT ref_id,ref_revision FROM extraction_owned WHERE apply_id=? AND member_unique=?", r.ID, memberUnique(m.Key)).Scan(&id, &rev); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return zero, partial()
			}
			return zero, err
		}
		if id != br.Ref.ID || rev != br.Ref.Revision {
			return zero, partial()
		}
		refs[m.Key] = br.Ref
		receipts = append(receipts, model.MemberReceipt{Key: m.Key, BeliefReceipt: br})
	}
	return model.GuardedApplyResult{Receipts: receipts, Outcome: r.Outcome, Replayed: true}, nil
}

// installConsistentTx checks marker, unit and installation rows of one window against each
// other. It only detects; it never repairs. A complete installation needs every unit committed
// and active/applied|empty_applied by the owned rows; otherwise it must be empty and incomplete.
func installConsistentTx(ctx context.Context, c querier, we model.WorkEpoch, emptyUnit bool) error {
	var total, committed int
	if err := c.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(state='committed'),0) FROM extraction_window_units WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&total, &committed); err != nil {
		return err
	}
	// reverse linkage: every apply that owns members of this window has its committed unit row
	var orphan int
	if err := c.QueryRowContext(ctx, `SELECT count(DISTINCT o.apply_id) FROM extraction_owned o WHERE o.work_key=? AND o.epoch=?
 AND NOT EXISTS(SELECT 1 FROM extraction_window_units u WHERE u.work_key=o.work_key AND u.epoch=o.epoch AND u.apply_id=o.apply_id AND u.state='committed')`, we.WorkKey, we.Epoch).Scan(&orphan); err != nil {
		return err
	}
	if orphan != 0 {
		return partial()
	}
	var owned int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_owned WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&owned); err != nil {
		return err
	}
	var install, outcome string
	var complete int
	if err := c.QueryRowContext(ctx, "SELECT install,outcome,complete FROM extraction_window_install WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&install, &outcome, &complete); err != nil {
		return err
	}
	if emptyUnit && total != 1 {
		return partial()
	}
	if total == 0 || committed == 0 {
		return partial()
	}
	if committed == total {
		want := model.OutcomeApplied
		if owned == 0 {
			want = model.OutcomeEmptyApplied
		}
		if complete != 1 || install != model.InstallActive || outcome != want {
			return partial()
		}
		return nil
	}
	if complete != 0 || install != "" || outcome != "" {
		return partial()
	}
	return nil
}
