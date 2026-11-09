package projection

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSolProjectionDeltaVerifiesCompletePlaceholderSet(t *testing.T) {
	for name, sql := range map[string]string{
		"placeholder_has_blob": "UPDATE artifacts SET blob='synthetic/unexpected-blob'",
		"extra_artifact":       "INSERT INTO artifacts(id,space_id,digest,size,blob,deleted) SELECT 'extra-artifact',space_id,digest,size,'',0 FROM artifacts LIMIT 1",
		"extra_conversation":   "INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id,deleted) SELECT 'extra-conversation',space_id,provider,origin,'extra-ext','synthetic-extra','','',0 FROM conversations LIMIT 1",
		"extra_revision":       "INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) SELECT event_id,revision+99,artifact_id,digest,body,raw,part_raw FROM event_revisions LIMIT 1",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			m, out := f.projectDev(t, "baseline")
			db := mustOpenRW(t, filepath.Join(out, "minerva.db"))
			if _, err := db.Exec(sql); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			h, err := StoreManifestSHA(context.Background(), out)
			if err != nil {
				t.Fatal(err)
			}
			if h == m.StoreManifestSHA256 {
				t.Fatal("fixture did not change store hash")
			}
			m.StoreManifestSHA256 = h
			p := f.out("candidate.json")
			solWriteManifest(t, p, m)
			rep, err := Verify(context.Background(), VerifyRequest{StoreDir: out, ManifestPath: p, SnapshotPath: f.snap, ExpectSnapshotSHA: f.snapSHA, ScopeFile: f.dev})
			if err == nil {
				t.Fatalf("nonconforming placeholder set accepted against pinned snapshot: %+v", rep)
			}
		})
	}
}
