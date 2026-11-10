package rundb

import (
	"database/sql"

	"aluna/minerva/experiments/g3/ident"
)

// AttemptCost is what the ledger knows about the money of one attempt.
type AttemptCost struct {
	AttemptID   string
	Billing     Billing
	ReservePico int64
	CostPico    int64 // meaningful only when Known
	Known       bool  // metered and settled or reconciled; subscription and local are never priced as zero
	UnknownHeld bool  // the attempt is unknown and its reserve is still held
}

// AttemptCosts derives per-attempt cost from the stage ledger of a scope; read-only.
func (d *DB) AttemptCosts(scope string) (map[string]AttemptCost, error) {
	rows, err := d.db.Query(`SELECT l.attempt_id, l.kind, l.billing, l.delta_pico, a.reserve_pico FROM ledger l JOIN attempt a ON a.id=l.attempt_id WHERE l.stage=? ORDER BY l.seq`, scope)
	if err != nil {
		return nil, ident.Fail(ident.CodeUnreadable, "ledger")
	}
	defer rows.Close()
	out := map[string]AttemptCost{}
	for rows.Next() {
		var id, kind, billing string
		var delta sql.NullInt64
		var reserve int64
		if err := rows.Scan(&id, &kind, &billing, &delta, &reserve); err != nil {
			return nil, err
		}
		c := out[id]
		c.AttemptID, c.Billing, c.ReservePico = id, Billing(billing), reserve
		metered := c.Billing == BillingMetered
		switch kind {
		case KindUnknown:
			c.UnknownHeld = metered
			c.Known = false
		case KindSettle, KindReconcile:
			if metered && delta.Valid {
				c.Known, c.UnknownHeld, c.CostPico = true, false, reserve+delta.Int64
			}
		}
		out[id] = c
	}
	return out, rows.Err()
}
