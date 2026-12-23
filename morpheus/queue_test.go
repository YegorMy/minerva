package morpheus

import (
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
)

func TestQueueCaptureWithoutAttemptStaysEligible(t *testing.T) {
	e, client := planRig(t)
	x, err := New(pa, e.st, BackendGenerator(client), batchTestPrice{}, nil, Config{Owner: "queue-test", Template: &e.tmpl, Apply: e.st})
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDriver(x, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Plan(e.ctx); err != nil {
		t.Fatal(err)
	}
	b, err := NewBatchRun(x, e.st, client, filepath.Join(e.root, "capture-only"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Prepare(e.ctx, e.job.ID, BatchLimits{Requests: 1, FileBytes: 1 << 20, InputTokens: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	ro, err := sqlite.OpenReadOnly(e.ctx, e.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	q, err := ro.ReadJobQueue(e.ctx, pa, e.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if q.WorkWindows != int64(len(e.cr.Windows)) || q.EligibleWindows != q.WorkWindows || q.Ledger != e.totals(e.job) {
		t.Fatalf("capture was counted as a dispatch: %+v", q)
	}
}
