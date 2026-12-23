package rundb

import (
	"database/sql"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
)

// WithTx runs a short SQL callback atomically. A writable DB must already hold the
// process lock acquired by Lease; its single operator releases it after all work
// finishes. OpenReadOnly handles need no lease and SQLite prevents their writes.
// Extensions create their own tables here when explicitly initialized.
//
// The callback must not call methods on this DB, perform external I/O, commit or
// roll back the transaction, or retain it after returning. There is one connection
// per handle. Returning an error rolls back every write made by the callback.
func (d *DB) WithTx(fn func(*sql.Tx) error) error {
	if fn == nil {
		return ident.Fail(ident.CodeUsage, "transaction callback")
	}
	if !d.ro && (d.lock == nil || !d.leased) {
		return ident.Fail(ident.CodeUsage, "write transaction requires process lease")
	}
	return d.tx(fn)
}
