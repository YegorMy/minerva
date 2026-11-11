package armdb_test

import (
	"database/sql"
	"path/filepath"

	"aluna/minerva/experiments/evalkit/rundb"

	_ "modernc.org/sqlite"
)

// testDB is a stand-in for *rundb.DB until its WithTx lands: the real rundb handle for
// the task/attempt/ledger lifecycle, plus a second SQLite connection to the same file
// for WithTx and for inspecting rows. There is no fencing; one process owns the run.
type testDB struct {
	*rundb.DB
	aux *sql.DB
	dir string
}

func openTestDB(dir string) (*testDB, error) {
	db, err := rundb.Open(dir)
	if err != nil {
		return nil, err
	}
	aux, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "run.db")+
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	aux.SetMaxOpenConns(1)
	return &testDB{DB: db, aux: aux, dir: dir}, nil
}

func (d *testDB) WithTx(fn func(*sql.Tx) error) error {
	tx, err := d.aux.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (d *testDB) close() { d.aux.Close(); d.DB.Close() }
