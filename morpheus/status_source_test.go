package morpheus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

func statusSourceEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, true, time.Now().UTC())
	x := e.exec(e.st, "status-source", true, func(c *Config) { c.Apply = e.st })
	d, err := NewDriver(x, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Run(e.ctx); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestStatusSourceReuseSeesChangesBetweenReports(t *testing.T) {
	for _, name := range []string{"path", "revision", "binding", "correction", "denied", "deleted"} {
		t.Run(name, func(t *testing.T) {
			e := statusSourceEnv(t)
			gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
				e.mu.Lock()
				defer e.mu.Unlock()
				if r.Operation == policy.SourceRead && e.denied[r.ObjectID] {
					return errors.New("synthetic denial")
				}
				return nil
			})
			ro, err := sqlite.OpenReadOnly(e.ctx, e.root, nil, gate)
			if err != nil {
				t.Fatal(err)
			}
			defer ro.Close()
			// Even a caller retaining the reuse scope must get the current source on the next report.
			ctx := storage.WithSourceReuse(e.ctx)
			before, err := ro.ReadJobSnapshot(ctx, pa, e.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(before.Windows) != len(e.cr.Windows) {
				t.Fatal("status lost planned windows")
			}
			for _, w := range before.Windows {
				if w.Outcome.Class != model.OutcomeMapped {
					t.Fatalf("setup outcome %s", w.Outcome.Class)
				}
			}
			var query string
			switch name {
			case "path":
				query = "UPDATE conversations SET active_leaf_event_id='a/e1' WHERE id='c1'"
			case "revision":
				query = `INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) SELECT event_id,2,artifact_id,'revised',body,raw,part_raw FROM event_revisions WHERE event_id='a/e1' AND revision=1; UPDATE events SET current_revision=2 WHERE id='a/e1'`
			case "binding":
				if _, err := e.st.PutTimeBinding(e.ctx, owner, "a", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Asia/Tokyo"}); err != nil {
					t.Fatal(err)
				}
			case "correction":
				_, err = e.raw.ExecContext(e.ctx, "INSERT INTO corrections(id,space_id,body,outcome,author,recorded_at) VALUES('later','a','{}','x','test',?)", time.Now().UTC().Format(time.RFC3339Nano))
				query = "INSERT INTO correction_guard(correction_id,event_id,event_revision,part_index,utf8_start,utf8_end) VALUES('later','a/e1',1,NULL,NULL,NULL)"
			case "denied":
				e.deny("a/e1")
			case "deleted":
				query = "UPDATE events SET deleted=1 WHERE id='a/e1'"
			}
			if err != nil {
				t.Fatal(err)
			}
			if query != "" {
				if _, err = e.raw.ExecContext(e.ctx, query); err != nil {
					t.Fatal(err)
				}
			}
			after, err := ro.ReadJobSnapshot(ctx, pa, e.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(after.Windows) != len(before.Windows) || after.Ledger != before.Ledger || e.totals(e.job) != before.Ledger {
				t.Fatal("status changed work denominator or accounting")
			}
			for i, w := range after.Windows {
				if name == "correction" && i > 0 {
					if w.Outcome.Class != model.OutcomeMapped {
						t.Fatal("correction affected an unrelated window")
					}
					continue
				}
				if w.Outcome.Class == model.OutcomeMapped {
					t.Fatalf("%s remained current", name)
				}
				if name == "denied" && w.Outcome.Class != model.OutcomeDenied {
					t.Fatal("revoked source was not denied")
				}
				if name == "correction" && w.Outcome.Currency != model.ReasonGuardCorrectionNew {
					t.Fatal("new correction was lost")
				}
			}
		})
	}
}

func TestStatusSourceReuseChecksPolicyDuringReport(t *testing.T) {
	e := statusSourceEnv(t)
	denied := false
	secondWork := model.WorkKey("a", pa.Principal, conv, e.cr.Windows[1].Key, e.job.ConfigID)
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.ObjectID == secondWork {
			denied = true // revoke a path event while authorizing the second window
		}
		if denied && r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("synthetic revocation")
		}
		return nil
	})
	ro, err := sqlite.OpenReadOnly(e.ctx, e.root, nil, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	snap, err := ro.ReadJobSnapshot(e.ctx, pa, e.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Windows) != len(e.cr.Windows) {
		t.Fatal("status lost planned windows")
	}
	for i, w := range snap.Windows {
		want := model.OutcomeDenied
		if i == 0 {
			want = model.OutcomeMapped
		}
		if w.Outcome.Class != want {
			t.Fatalf("window %d outcome %s, want %s", i, w.Outcome.Class, want)
		}
	}
}

func TestStatusSourceReuseKeepsOneDatabaseSnapshot(t *testing.T) {
	e := statusSourceEnv(t)
	changed := false
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if !changed && r.Operation == policy.SourceRead && r.ObjectID == conv {
			changed = true
			_, err := e.raw.ExecContext(e.ctx, "UPDATE conversations SET active_leaf_event_id='a/e1' WHERE id='c1'")
			return err
		}
		return nil
	})
	ro, err := sqlite.OpenReadOnly(e.ctx, e.root, nil, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ctx := storage.WithSourceReuse(e.ctx)
	first, err := ro.ReadJobSnapshot(ctx, pa, e.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("source did not change during the read transaction")
	}
	if len(first.Windows) != len(e.cr.Windows) {
		t.Fatal("status lost planned windows")
	}
	for _, w := range first.Windows {
		if w.Outcome.Class != model.OutcomeMapped {
			t.Fatal("report mixed database snapshots")
		}
	}
	second, err := ro.ReadJobSnapshot(ctx, pa, e.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Windows) != len(first.Windows) {
		t.Fatal("path change altered the report denominator")
	}
	for _, w := range second.Windows {
		if w.Outcome.Currency != model.ReasonGuardPathChanged {
			t.Fatal("next report did not see the new path")
		}
	}
}
