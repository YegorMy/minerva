package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExtractQueueIsOperationalReadOnlyJSON(t *testing.T) {
	x := newE2E(t, time.Now().UTC())
	r, err := x.run()
	if err != nil {
		t.Fatal(err)
	}
	calls, before := x.gen.count(), fileSnapshot(t, x.data)
	path := filepath.Join(x.dir, "queue.json")
	out, err := x.do("extract", "queue", "--space", "a", "--job", r.Identities.JobID, "--report", path)
	if err != nil {
		t.Fatal(err)
	}
	var q queueDocument
	oneJSON(t, out, &q)
	if q.Kind != "extract-queue/1" || q.QualityChecked || q.JobID != r.Identities.JobID || q.WorkWindows != 4 || q.EligibleWindows != 0 || q.Ledger.SubscriptionCalls != 4 {
		t.Fatalf("queue: %+v", q)
	}
	if x.gen.count() != calls || fileSnapshot(t, x.data) != before {
		t.Fatal("queue ran a model or changed the store")
	}
	if strings.Contains(out, "Mia is cat") || strings.Contains(out, "stmt i1") || strings.Contains(out, `"accepted"`) {
		t.Fatal("queue leaked content or claimed quality")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != out {
		t.Fatal("report differs from stdout")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("report permissions")
	}
	for _, args := range [][]string{{"extract", "queue", "--space", "b", "--job", q.JobID}, {"extract", "queue", "--space", "a", "--job", "missing"}} {
		if _, err = x.do(args...); err == nil || codeOf(t, err) != 2 {
			t.Fatalf("queue refusal: %v", err)
		}
	}
}

func TestExtractQueueInvalidArgumentsDoNotOpenStore(t *testing.T) {
	for _, args := range [][]string{{"extract", "queue"}, {"extract", "queue", "--space", "a"}, {"extract", "queue", "--job", "j"}, {"extract", "queue", "--space", "a", "--job", "j", "--allow-hosted"}, {"extract", "queue", "--space", "a", "--job", "j", "extra"}} {
		r := newRig(t)
		r.refused(args, "")
	}
}
