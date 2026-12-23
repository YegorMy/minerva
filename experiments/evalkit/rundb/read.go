package rundb

import (
	"context"
	"errors"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/money"
)

// AttemptCost is what the ledger knows about the money of one attempt.
type AttemptCost = money.AttemptCost

// AttemptCosts reads the shared accounting module; it never mutates the run.
func (d *DB) AttemptCosts(scope string) (map[string]AttemptCost, error) {
	costs, err := money.RunAttemptCosts(context.Background(), d.db, scope)
	if errors.Is(err, money.ErrRunLedgerRead) {
		return nil, ident.Fail(ident.CodeUnreadable, "ledger")
	}
	return costs, err
}

// Scopes lists the budget scopes of the run.db in id order; read-only.
func (d *DB) Scopes() ([]string, error) {
	rows, err := d.db.Query(`SELECT id FROM run ORDER BY id`)
	if err != nil {
		return nil, ident.Fail(ident.CodeUnreadable, "run scopes")
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
