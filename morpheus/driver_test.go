package morpheus

import (
	"errors"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

var _ DriverStore = (*sqlite.Store)(nil)

func TestNewDriverBoundsConcurrencyAndRequiresInputs(t *testing.T) {
	e := newEnv(t, false)
	ex := e.exec(e.st, "drv", false)
	good := DriverConfig{Auth: pa, Space: "a", JobID: "j"}
	if _, err := NewDriver(ex, e.st, good); err != nil {
		t.Fatal(err)
	}
	for _, k := range []int{1, 8, 16, 32} {
		c := good
		c.Concurrency = k
		if _, err := NewDriver(ex, e.st, c); err != nil {
			t.Fatalf("concurrency %d: %v", k, err)
		}
	}
	bad := good
	bad.Concurrency = 33
	if _, err := NewDriver(ex, e.st, bad); model.ReasonOf(err) != model.ReasonUnsupportedMode || !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("concurrency 33: %v", err)
	}
	for name, c := range map[string]DriverConfig{"no auth": {Space: "a", JobID: "j"}, "no space": {Auth: pa, JobID: "j"}, "no job or spec": {Auth: pa, Space: "a"}} {
		if _, err := NewDriver(ex, e.st, c); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := NewDriver(nil, e.st, good); err == nil {
		t.Error("nil executor accepted")
	}
}

func TestResumeWithoutAJobIDIsRefused(t *testing.T) {
	e := newEnv(t, false)
	ex := e.exec(e.st, "drv", false)
	spec := e.job.JobSpec
	d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", Spec: &spec})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Resume(e.ctx); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("%v", err)
	}
}
