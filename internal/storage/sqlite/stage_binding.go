package sqlite

// RFC-014 P2.2a time bindings. Rows are immutable content; the single active row per
// (space, provider, origin, scope) selects the binding. The effective binding of a conversation is
// source (scope id = conversation id) -> corpus -> unknown. Several matching active corpus
// candidates (also with different scope ids) are ambiguous and refuse; the host zone is never used.

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

var _ storage.TimeBindingStore = (*Store)(nil)

type bindingRow struct {
	sha, js string
}

func activeBindings(ctx context.Context, c querier, space, provider, origin, kind, id string, byID bool) ([]bindingRow, error) {
	q := "SELECT binding_sha256,binding_json FROM extraction_time_binding WHERE space_id=? AND provider=? AND origin=? AND scope_kind=? AND active=1"
	args := []any{space, provider, origin, kind}
	if byID {
		q += " AND scope_id=?"
		args = append(args, id)
	}
	rows, err := c.QueryContext(ctx, q+" ORDER BY scope_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bindingRow
	for rows.Next() {
		var r bindingRow
		if err := rows.Scan(&r.sha, &r.js); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func decodeBinding(r bindingRow) (model.TimeBinding, string, error) {
	var b model.TimeBinding
	if err := json.Unmarshal([]byte(r.js), &b); err != nil || b.SHA256() != r.sha {
		return model.TimeBinding{}, "", model.ErrConflict // a stored binding that does not hash to its identity is never used
	}
	return b, r.sha, nil
}

// effectiveBindingTx resolves the binding of a conversation inside the caller's transaction.
func effectiveBindingTx(ctx context.Context, c querier, space, provider, origin, conversationID string) (model.TimeBinding, string, error) {
	src, err := activeBindings(ctx, c, space, provider, origin, "source", conversationID, true)
	if err != nil {
		return model.TimeBinding{}, "", err
	}
	if len(src) == 1 {
		return decodeBinding(src[0])
	}
	if len(src) > 1 {
		return model.TimeBinding{}, "", reasoned(model.ErrConflict, model.ReasonBindingAmbiguous)
	}
	corp, err := activeBindings(ctx, c, space, provider, origin, "corpus", "", false)
	if err != nil {
		return model.TimeBinding{}, "", err
	}
	switch len(corp) {
	case 0:
		return model.TimeBinding{}, "", nil
	case 1:
		return decodeBinding(corp[0])
	}
	return model.TimeBinding{}, "", reasoned(model.ErrConflict, model.ReasonBindingAmbiguous)
}

// PutTimeBinding is owner-only (like BeginGeneration) and makes b the single active binding of its scope.
func (s *Store) PutTimeBinding(ctx context.Context, auth model.Auth, space string, b model.TimeBinding) (string, error) {
	if err := s.authorize(ctx, auth, space, policy.IndexRebuild, "time-binding"); err != nil {
		return "", err
	}
	if err := b.Validate(); err != nil {
		return "", err
	}
	sha := b.SHA256()
	js, _ := json.Marshal(b)
	err := s.txn(ctx, "put_binding", func(c querier) error {
		if _, err := c.ExecContext(ctx, `UPDATE extraction_time_binding SET active=0 WHERE space_id=? AND provider=? AND origin=? AND scope_kind=? AND scope_id=? AND binding_sha256<>? AND active=1`,
			space, b.Provider, b.Origin, b.ScopeKind, b.ScopeID, sha); err != nil {
			return err
		}
		var one int
		err := c.QueryRowContext(ctx, `SELECT 1 FROM extraction_time_binding WHERE space_id=? AND provider=? AND origin=? AND scope_kind=? AND scope_id=? AND binding_sha256=?`,
			space, b.Provider, b.Origin, b.ScopeKind, b.ScopeID, sha).Scan(&one)
		if err == nil {
			_, err = c.ExecContext(ctx, `UPDATE extraction_time_binding SET active=1 WHERE space_id=? AND provider=? AND origin=? AND scope_kind=? AND scope_id=? AND binding_sha256=?`,
				space, b.Provider, b.Origin, b.ScopeKind, b.ScopeID, sha)
			return err
		}
		if err != sql.ErrNoRows {
			return err
		}
		_, err = c.ExecContext(ctx, `INSERT INTO extraction_time_binding(space_id,provider,origin,scope_kind,scope_id,binding_sha256,binding_json,active,created_at) VALUES(?,?,?,?,?,?,?,1,?)`,
			space, b.Provider, b.Origin, b.ScopeKind, b.ScopeID, sha, string(js), ts(time.Now()))
		return err
	})
	if err != nil {
		return "", err
	}
	return sha, nil
}

// EffectiveTimeBinding resolves source -> corpus -> unknown (zero binding, empty sha).
func (s *Store) EffectiveTimeBinding(ctx context.Context, auth model.Auth, space, provider, origin, conversationID string) (model.TimeBinding, string, error) {
	if err := s.authorize(ctx, auth, space, policy.SourceRead, conversationID); err != nil {
		return model.TimeBinding{}, "", err
	}
	var b model.TimeBinding
	var sha string
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		b, sha, err = effectiveBindingTx(ctx, c, space, provider, origin, conversationID)
		return err
	})
	return b, sha, err
}
