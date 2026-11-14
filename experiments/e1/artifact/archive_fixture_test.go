package artifact

import (
	"os"
	"path/filepath"
	"testing"
)

type archiveFixture struct {
	t   *testing.T
	dir string
}

func archiveJournal(t *testing.T, dir string) *archiveFixture {
	t.Helper()
	return &archiveFixture{t, dir}
}
func (j *archiveFixture) append(v any) error {
	b, e := JSONLine(v)
	if e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(j.dir, JournalName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	_, e = f.Write(b)
	return e
}
func (j *archiveFixture) AppendStarted(s AttemptStarted) error {
	s.Schema, s.Type = JournalSchema, TypeAttemptStarted
	return j.append(s)
}
func (j *archiveFixture) AppendFinished(f AttemptFinished) error {
	f.Schema, f.Type = JournalSchema, TypeAttemptFinished
	if f.Result != nil && f.Result.Rejected == nil {
		f.Result.Rejected = []Rejection{}
	}
	return j.append(f)
}
func (j *archiveFixture) Close() error { return nil }
