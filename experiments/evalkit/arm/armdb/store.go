// Package armdb persists the Arm executor over evalkit/rundb: the arm tables (parent,
// observations, handles, final), the bridge that implements arm.StepJournal,
// arm.Admission and arm.ModelCaller on top of a fenced rundb store, parent finalization
// and the arm export reader.
//
// Status: red checkpoint. The types and signatures below are declared so that the W01-W09
// tests compile; every constructor returns an error until the implementation lands.
package armdb

import (
	"database/sql"
	"errors"
	"time"

	"aluna/minerva/experiments/evalkit/rundb"
)

// WriterFence mirrors the rundb seam type of Sol's writer checkpoint (M030). Owner is a
// fresh opaque acquisition token. MIRROR: replaced by rundb.WriterFence when the seam
// merges into evalkit/rundb.
type WriterFence struct{ Scope, Owner string }

// Mirrors of the seam errors (rundb.ErrLeaseLost, rundb.ErrExtensionMismatch) and of the
// typed ordinal conflict AdmitFenced returns for a wrong expectedN.
var (
	ErrLeaseLost         = errors.New("armdb: writer lease lost")
	ErrExtensionMismatch = errors.New("armdb: extension version or DDL mismatch")
	ErrOrdinalConflict   = errors.New("armdb: attempt ordinal conflict")
)

// FencedStore is the surface of rundb.DB that the bridge may use. The write methods
// mirror the seam signatures of the rundb writer checkpoint EXACTLY (types from
// evalkit/rundb); the bridge never calls the naked legacy AddTasks/Admit/Finish/
// RecoverRunning. The read methods already exist on rundb.DB.
type FencedStore interface {
	WriterTx(f WriterFence, now time.Time, fn func(*sql.Tx) error) error
	InitExtension(f WriterFence, now time.Time, name string, version int, ddl string) error
	ReadTx(fn func(*sql.Tx) error) error

	AddTasksFenced(f WriterFence, now time.Time, tasks []rundb.TaskSpec) error
	AdmitFenced(f WriterFence, in rundb.AdmitIn, expectedN int) (rundb.Admission, error)
	FinishFenced(f WriterFence, in rundb.FinishIn) (bool, error)
	RecoverRunningFenced(f WriterFence, now time.Time) (int, error)

	Tasks(scope string) ([]rundb.TaskRow, error)
	Attempts(taskID string) ([]rundb.AttemptRow, error)
	Exposure(scope string) (rundb.Exposure, error)
	Calls(scope string) (int, error)
}
