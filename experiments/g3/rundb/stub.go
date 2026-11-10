package rundb

import (
	"errors"
	"io"
	"time"
)

var errNotImplemented = errors.New("rundb: not implemented")

// DB is an open run.db.
type DB struct{}

func Open(runDir string) (*DB, error)         { return nil, errNotImplemented }
func OpenReadOnly(runDir string) (*DB, error) { return nil, errNotImplemented }
func (d *DB) Close() error                    { return errNotImplemented }

// EnsureRun creates the scope, or verifies the stored identity byte for byte (identity_drift).
func (d *DB) EnsureRun(s RunSpec) (RunRow, error)          { return RunRow{}, errNotImplemented }
func (d *DB) Run(scope string) (RunRow, error)             { return RunRow{}, errNotImplemented }
func (d *DB) AddTasks(ts []TaskSpec) error                 { return errNotImplemented }
func (d *DB) Tasks(scope string) ([]TaskRow, error)        { return nil, errNotImplemented }
func (d *DB) Attempts(taskID string) ([]AttemptRow, error) { return nil, errNotImplemented }

// Admit grants one dispatch of a task in a single transaction: allocation open, task
// dispatchable, attempts and calls caps, stage cap; it writes the reserve.
func (d *DB) Admit(in AdmitIn) (Admission, error) { return Admission{}, errNotImplemented }

// Finish applies an outcome only when the fence matches; otherwise the late result is kept
// (late_result_sha) and applied is false.
func (d *DB) Finish(in FinishIn) (bool, error) { return false, errNotImplemented }

// RecoverRunning turns every running attempt (a crash before reply) into unknown, keeping its reserve.
func (d *DB) RecoverRunning(now time.Time) (int, error) { return 0, errNotImplemented }

// Reconcile proves the outcome of an unknown attempt and releases or settles its reserve.
func (d *DB) Reconcile(attemptID string, costPico int64, now time.Time) error {
	return errNotImplemented
}
func (d *DB) Exposure(scope string) (Exposure, error) { return Exposure{}, errNotImplemented }
func (d *DB) Calls(scope string) (int, error)         { return 0, errNotImplemented }

// Settle closes the allocation of a scope; idempotent.
func (d *DB) Settle(scope string, now time.Time) (SettleResult, error) {
	return SettleResult{}, errNotImplemented
}

// Lease takes the single-owner run lease of a scope.
func (d *DB) Lease(scope, owner string, ttl time.Duration, now time.Time) error {
	return errNotImplemented
}
func (d *DB) Unlease(scope, owner string) error { return errNotImplemented }

// ExportLedger writes the stage ledger as JSONL.
func (d *DB) ExportLedger(w io.Writer) error { return errNotImplemented }

// ID is the content id of an allocation: hash(scope, stage, cap, calls cap, parent plan).
func (a Allocation) ID() string { return "" }

// SealAllocation appends the allocation line to the aggregate ledger under its file lock.
func SealAllocation(ledgerPath string, a Allocation, totalCapPico int64, now time.Time) (string, error) {
	return "", errNotImplemented
}

// SettleAllocation appends the settlement line once.
func SettleAllocation(ledgerPath string, s SettleResult, reportSHA string, now time.Time) error {
	return errNotImplemented
}
