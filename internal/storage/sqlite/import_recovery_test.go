package sqlite

import (
	"errors"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

func TestRecoverImportCompleteReplayRestoresSourceWithoutChangingEvidence(t *testing.T) {
	for _, terminal := range []string{"failed", ""} {
		t.Run("broken_"+terminal, func(t *testing.T) {
			f := newFx(t)
			fp := hexSHA("synthetic snapshot") + ";adapter=2"
			artifact := app.Artifact{ID: "recovery-art", SpaceID: "a", Digest: hexSHA("synthetic bytes"), Blob: hexSHA("a") + "/" + hexSHA("synthetic bytes")}
			begin := func() string {
				id, err := f.s.BeginImport(f.ctx, owner, "a", "claude", "test", fp, []app.Artifact{artifact})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			at := time.Now().UTC()
			event := func(id, parent, text string, n int64) model.Event {
				return model.Event{ID: id, ConversationID: "recovery-conv", ExternalID: id, ParentID: parent, Role: "user", Kind: "user", Ordinal: n, OccurredAt: &at, ArtifactID: artifact.ID, Raw: []byte(`{}`), Locator: id, Parts: []model.Part{{Kind: "text", Text: text}}}
			}
			one, two := event("recover-e1", "", "synthetic first message", 1), event("recover-e2", "recover-e1", "synthetic final message", 2)
			commit := func(id, leaf string, evs ...model.Event) {
				_, err := f.s.CommitBatch(f.ctx, owner, id, "a", app.Batch{Conversations: []model.Conversation{{ID: "recovery-conv", SpaceID: "a", Provider: "claude", Origin: "test", ExternalID: "recovery-conv", ActiveLeafEventID: leaf}}, Events: evs})
				if err != nil {
					t.Fatal(err)
				}
			}
			broken := begin()
			commit(broken, one.ID, one)
			if terminal != "" {
				if err := f.s.FinishImport(f.ctx, owner, broken, "a", terminal, 3); err != nil {
					t.Fatal(err)
				}
			}
			f.reopen() // a crash may leave running; only one writer survives
			proof := begin()
			commit(proof, two.ID, one, two)
			if err := f.s.FinishImport(f.ctx, owner, proof, "a", "completed", 0); err != nil {
				t.Fatal(err)
			}
			obs, err := f.s.ReadObservation(f.ctx, owner, "a", "recovery-conv")
			if err != nil || obs.Reason != model.ReasonImportUnsettled {
				t.Fatalf("completed alone settled failed run: %+v %v", obs, err)
			}
			count := func(table string) int {
				var n int
				if err := f.s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			tables := []string{"events", "event_revisions", "occurrences", "conversations", "artifacts"}
			before := map[string]int{}
			for _, table := range tables {
				before[table] = count(table)
			}
			readCounters := func() []int {
				out := make([]int, 4)
				if err := f.s.db.QueryRow("SELECT created,revised,unchanged,warnings FROM import_runs WHERE id=?", broken).Scan(&out[0], &out[1], &out[2], &out[3]); err != nil {
					t.Fatal(err)
				}
				return out
			}
			counters := readCounters()
			r, err := f.s.RecoverImport(f.ctx, owner, "a", broken, proof)
			if err != nil || !r.Newly || r.Status != "recovered" || r.Fingerprint != fp {
				t.Fatalf("recovery %+v %v", r, err)
			}
			obs, err = f.s.ReadObservation(f.ctx, owner, "a", "recovery-conv")
			if err != nil || obs.Status != model.ReadOK || len(obs.Manifest.Path) != 2 || obs.Manifest.ActiveLeafEventID != two.ID {
				t.Fatalf("recovered source %+v %v", obs, err)
			}
			for _, table := range tables {
				if count(table) != before[table] {
					t.Fatal("recovery changed evidence", table)
				}
			}
			for i, n := range readCounters() {
				if n != counters[i] {
					t.Fatal("partial counters changed")
				}
			}
			f.reopen()
			r, err = f.s.RecoverImport(f.ctx, owner, "a", broken, proof)
			if err != nil || r.Newly {
				t.Fatalf("replay %+v %v", r, err)
			}
			var audits int
			if err = f.s.db.QueryRow("SELECT count(*) FROM audit_events WHERE operation='import.recover' AND target_id=?", broken+"<-"+proof).Scan(&audits); err != nil || audits != 1 {
				t.Fatalf("audit %d %v", audits, err)
			}
		})
	}
}

func TestRecoverImportRefusesUnprovenReplay(t *testing.T) {
	for _, kind := range []string{"snapshot", "adapter", "provider", "origin", "space", "not_completed", "older", "not_owner", "completed_target"} {
		t.Run(kind, func(t *testing.T) {
			f := newFx(t)
			fp := hexSHA("same bytes") + ";adapter=2"
			begin := func(space, provider, origin, fingerprint string) string {
				id, err := f.s.BeginImport(f.ctx, owner, space, provider, origin, fingerprint, nil)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			var older string
			if kind == "older" {
				older = begin("a", "claude", "test", fp)
			}
			broken := begin("a", "claude", "test", fp)
			targetStatus := "failed"
			if kind == "completed_target" {
				targetStatus = "completed"
			}
			if err := f.s.FinishImport(f.ctx, owner, broken, "a", targetStatus, 0); err != nil {
				t.Fatal(err)
			}
			space, provider, origin, proofFP := "a", "claude", "test", fp
			switch kind {
			case "snapshot":
				proofFP = hexSHA("other bytes") + ";adapter=2"
			case "adapter":
				proofFP = hexSHA("same bytes") + ";adapter=1"
			case "provider":
				provider = "codex"
			case "origin":
				origin = "other"
			case "space":
				space = "b"
			}
			proof := older
			if proof == "" {
				proof = begin(space, provider, origin, proofFP)
			}
			proofStatus := "completed"
			if kind == "not_completed" {
				proofStatus = "failed"
			}
			if err := f.s.FinishImport(f.ctx, owner, proof, space, proofStatus, 0); err != nil {
				t.Fatal(err)
			}
			a := owner
			if kind == "not_owner" {
				a = model.Auth{Principal: "writer", Spaces: []string{"a"}, Writable: true}
			}
			if _, err := f.s.RecoverImport(f.ctx, a, "a", broken, proof); err == nil {
				t.Fatal("accepted unproven recovery")
			}
			var got string
			if err := f.s.db.QueryRow("SELECT status FROM import_runs WHERE id=?", broken).Scan(&got); err != nil || got != targetStatus {
				t.Fatalf("refusal mutated target %s %v", got, err)
			}
			var audits int
			if err := f.s.db.QueryRow("SELECT count(*) FROM audit_events WHERE operation='import.recover'").Scan(&audits); err != nil || audits != 0 {
				t.Fatal("refusal wrote audit")
			}
		})
	}
}

func TestRecoverImportIsAtomicAndTargetsOnlyOneRun(t *testing.T) {
	f := newFx(t)
	fp := hexSHA("snapshot") + ";adapter=2"
	begin := func(fingerprint, status string) string {
		id, err := f.s.BeginImport(f.ctx, owner, "a", "claude", "test", fingerprint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.s.FinishImport(f.ctx, owner, id, "a", status, 0); err != nil {
			t.Fatal(err)
		}
		return id
	}
	broken := begin(fp, "failed")
	other := begin(hexSHA("other snapshot")+";adapter=2", "failed")
	proof := begin(fp, "completed")
	f.s.faultBeforeCommit = func(op string) error {
		if op == "recover_import" {
			return errors.New("synthetic rollback")
		}
		return nil
	}
	if _, err := f.s.RecoverImport(f.ctx, owner, "a", broken, proof); err == nil {
		t.Fatal("fault did not roll back")
	}
	f.s.faultBeforeCommit = nil
	var status string
	f.s.db.QueryRow("SELECT status FROM import_runs WHERE id=?", broken).Scan(&status)
	if status != "failed" {
		t.Fatal("status escaped rollback")
	}
	if _, err := f.s.RecoverImport(f.ctx, owner, "a", broken, proof); err != nil {
		t.Fatal(err)
	}
	f.s.db.QueryRow("SELECT status FROM import_runs WHERE id=?", other).Scan(&status)
	if status != "failed" {
		t.Fatal("unrelated failed run was cleared")
	}
	var remaining int
	f.s.db.QueryRow("SELECT count(*) FROM import_runs WHERE status IN ('running','failed')").Scan(&remaining)
	if remaining != 1 {
		t.Fatal("origin unsettled counts", remaining)
	}
}
