package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// RecoverImport does not pretend a partial import was completed. It records the
// owner's proof that a later run fully replayed the same snapshot and adapter.
// Opening the Store already holds its exclusive writer lock; a running target
// must be an abandoned run, not an importer executing in a second process.
func (s *Store) RecoverImport(ctx context.Context, auth model.Auth, space, runID, completedRunID string) (r model.ImportRecoveryReceipt, err error) {
	err = s.txn(ctx, "recover_import", func(c querier) error {
		if !auth.Owner {
			return model.ErrDenied
		}
		if err := s.authorize(ctx, auth, space, policy.SourceIngest, runID); err != nil {
			return err
		}
		if runID == "" || completedRunID == "" || runID == completedRunID {
			return model.ErrInvalid
		}
		type record struct{ provider, origin, fingerprint, status, at string }
		load := func(id string) (v record, err error) {
			err = c.QueryRowContext(ctx, "SELECT provider,origin,fingerprint,status,recorded_at FROM import_runs WHERE id=? AND space_id=?", id, space).Scan(&v.provider, &v.origin, &v.fingerprint, &v.status, &v.at)
			if errors.Is(err, sql.ErrNoRows) {
				err = model.ErrNotFound
			}
			return v, err
		}
		broken, err := load(runID)
		if err != nil {
			return err
		}
		proof, err := load(completedRunID)
		if err != nil {
			return err
		}
		before, e1 := time.Parse(time.RFC3339Nano, broken.at)
		after, e2 := time.Parse(time.RFC3339Nano, proof.at)
		if proof.status != "completed" || broken.provider != proof.provider || broken.origin != proof.origin || broken.fingerprint == "" || broken.fingerprint != proof.fingerprint || e1 != nil || e2 != nil || !after.After(before) {
			return fmt.Errorf("import recovery requires a later completed replay of the same snapshot and adapter: %w", model.ErrConflict)
		}
		if broken.status != "running" && broken.status != "failed" && broken.status != "recovered" {
			return model.ErrConflict
		}
		r = model.ImportRecoveryReceipt{RunID: runID, CompletedRunID: completedRunID, SpaceID: space, Provider: broken.provider, Origin: broken.origin, Fingerprint: broken.fingerprint, Status: "recovered"}
		if broken.status == "recovered" {
			return nil
		}
		if _, err = c.ExecContext(ctx, "UPDATE import_runs SET status='recovered' WHERE id=? AND space_id=? AND status IN ('running','failed')", runID, space); err != nil {
			return err
		}
		// IDs are generated opaque run IDs. The pair preserves the replay proof in
		// the existing audit log without changing historical counters or schema.
		if err = audit(ctx, c, auth.Principal, "import.recover", runID+"<-"+completedRunID); err != nil {
			return err
		}
		r.Newly = true
		return nil
	})
	if err != nil {
		return model.ImportRecoveryReceipt{}, err
	}
	return r, nil
}
