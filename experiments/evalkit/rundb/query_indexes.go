package rundb

import "database/sql"

// queryIndexesSQL holds read-path indexes only. They change no row, order or
// result: ledger_stage keeps rowid order inside a stage, so SUMs and
// ORDER BY seq read the same sequence as a table scan. IF NOT EXISTS makes
// Open idempotent for new and existing run.db files, so schemaVersion is not
// bumped (the indexes are not part of the financial protocol).
const queryIndexesSQL = `
CREATE INDEX IF NOT EXISTS task_budget_scope ON task(budget_scope);
CREATE INDEX IF NOT EXISTS ledger_stage ON ledger(stage);
CREATE INDEX IF NOT EXISTS attempt_status ON attempt(status);
`

func ensureQueryIndexes(db *sql.DB) error {
	_, err := db.Exec(queryIndexesSQL)
	return err
}
