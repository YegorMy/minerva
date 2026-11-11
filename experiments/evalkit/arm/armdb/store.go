// Package armdb persists the Arm executor in the run.db of evalkit/rundb: the arm tables
// (parent, observations, handles, final), the bridge that implements arm.StepJournal,
// arm.Admission and arm.ModelCaller on top of rundb + attempt.RunTask, parent
// finalization and the export reader.
//
// One operator, one process per run (the rundb process lock already guarantees it): there
// is no fencing, owner token or takeover logic here.
//
// Status: red checkpoint. Signatures are declared so the tests compile; every
// constructor returns an error until the implementation lands.
package armdb

import (
	"database/sql"
	"time"

	"aluna/minerva/experiments/evalkit/rundb"
)

// RunDB is the part of *rundb.DB the bridge uses: the existing task/attempt lifecycle
// plus WithTx, the one new method (a transaction on the same handle, valid only while
// the process lock is held; a read snapshot on OpenReadOnly). Until WithTx lands in
// rundb, tests supply a stand-in.
type RunDB interface {
	WithTx(fn func(*sql.Tx) error) error

	AddTasks(tasks []rundb.TaskSpec) error
	Admit(in rundb.AdmitIn) (rundb.Admission, error)
	Finish(in rundb.FinishIn) (bool, error)
	RecoverRunning(now time.Time) (int, error)

	Tasks(scope string) ([]rundb.TaskRow, error)
	Attempts(taskID string) ([]rundb.AttemptRow, error)
	Exposure(scope string) (rundb.Exposure, error)
	Calls(scope string) (int, error)
}
