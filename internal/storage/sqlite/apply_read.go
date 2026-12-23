package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/YegorMy/minerva/model"
)

func (s *Store) LoadApply(ctx context.Context, auth model.Auth, applyID string) (model.ApplyRecord, model.ApplyPlan, error) {
	var rec model.ApplyRecord
	var plan model.ApplyPlan
	var planErr error
	err := s.snapshot(ctx, func(c querier) error {
		r, err := s.authApply(ctx, c, auth, applyID, false)
		if err != nil {
			return err
		}
		if rec, err = r.record(); err != nil {
			return err
		}
		plan, planErr = s.readPlanTx(ctx, c, auth, r)
		if errors.Is(planErr, model.ErrDeleted) {
			return nil // the hash-only record stays
		}
		return planErr
	})
	if err != nil {
		return model.ApplyRecord{}, model.ApplyPlan{}, err
	}
	if planErr != nil {
		return rec, model.ApplyPlan{}, planErr
	}
	return rec, plan, nil
}

func (s *Store) LoadWindowInstall(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowInstall, error) {
	if err := we.Validate(); err != nil {
		return model.WindowInstall{}, err
	}
	var out model.WindowInstall
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		out, err = s.installViewTx(ctx, c, auth, we)
		return err
	})
	if err != nil {
		return model.WindowInstall{}, err
	}
	return out, nil
}

// installViewTx is LoadWindowInstall inside the caller's transaction.
func (s *Store) installViewTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch) (model.WindowInstall, error) {
	out := model.WindowInstall{WorkEpoch: we}
	err := func() error {
		work, err := loadWork(ctx, c, we.WorkKey)
		if errors.Is(err, model.ErrNotFound) {
			return missingFor(auth)
		}
		if err != nil {
			return err
		}
		if work.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, work.Space, false, we.WorkKey); err != nil {
			return err
		}
		rows, err := c.QueryContext(ctx, "SELECT unit_ix,apply_id,state FROM extraction_window_units WHERE work_key=? AND epoch=? ORDER BY unit_ix", we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		allCommitted := true
		for rows.Next() {
			var u model.UnitState
			if err := rows.Scan(&u.Ix, &u.ApplyID, &u.State); err != nil {
				rows.Close()
				return err
			}
			if u.State != "committed" {
				allCommitted = false
			}
			out.Units = append(out.Units, u)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var install, outcome string
		var complete int
		err = c.QueryRowContext(ctx, "SELECT install,outcome,complete FROM extraction_window_install WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&install, &outcome, &complete)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out.Complete = complete == 1 && allCommitted && len(out.Units) > 0
		if out.Complete {
			out.Install, out.Outcome = install, outcome
		}
		return nil
	}()
	if err != nil {
		return model.WindowInstall{}, err
	}
	sort.Slice(out.Units, func(i, j int) bool { return out.Units[i].Ix < out.Units[j].Ix })
	return out, nil
}
