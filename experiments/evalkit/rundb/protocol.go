package rundb

import (
	"database/sql"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
)

// FinancialProtocol identifies run-local budgets, with no external allocation ledger.
const FinancialProtocol = "rundb-local-budget/1"
const (
	applicationID = 0x4d565244 // MVRD
	schemaVersion = 1
)

var errFinancialProtocol = ident.Fail(ident.CodeIdentityDrift, "run.db financial protocol: use a new run directory or the pinned legacy binary")

// checkProtocol never joins or creates a WAL. Headers were committed before WAL
// was enabled, so they also identify a current DB with a live writer.
func checkProtocol(path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&immutable=1")
	if err != nil {
		return errFinancialProtocol
	}
	defer db.Close()
	var application, version int
	if err := db.QueryRow("PRAGMA application_id").Scan(&application); err != nil {
		return errFinancialProtocol
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return errFinancialProtocol
	}
	if application != applicationID || version != schemaVersion {
		return errFinancialProtocol
	}
	return nil
}
