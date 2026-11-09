package projection

import (
	"context"
	"reflect"
)

// VerifyRequest names a projected store (baseline or per-profile execution copy), its manifest
// and, optionally, the scope file and the snapshot to cross-check against.
type VerifyRequest struct {
	StoreDir, ManifestPath, SnapshotPath, ExpectSnapshotSHA, ScopeFile string
}

type VerifyReport struct {
	Status              string `json:"status"`
	StoreManifestSHA256 string `json:"store_manifest_sha256"`
	Conversations       int    `json:"conversations"`
	Events              int    `json:"events"`
}

func ids(es []ConversationEntry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.ID
	}
	return out
}

// Verify recomputes the logical store hash from the store itself and checks it, the counts, the
// per-conversation path hashes and the time binding against the manifest. It never starts a new
// projection; with a snapshot it additionally re-reads the scoped conversations there.
func Verify(ctx context.Context, req VerifyRequest) (VerifyReport, error) {
	var rep VerifyReport
	m, err := ReadManifest(req.ManifestPath)
	if err != nil {
		return rep, err
	}
	if req.ScopeFile != "" {
		sc, err := ReadScope(req.ScopeFile)
		if err != nil {
			return rep, err
		}
		if sc.SHA256 != m.ScopeSHA256 || len(sc.IDs) != m.ScopeCount || !reflect.DeepEqual(sc.IDs, ids(m.PerConversation)) {
			return rep, refuse("scope_mismatch")
		}
	}
	sr, err := openStoreReader(ctx, req.StoreDir)
	if err != nil {
		return rep, err
	}
	defer sr.Close()
	sha, err := storeHash(ctx, sr.db)
	if err != nil {
		return rep, err
	}
	if sha != m.StoreManifestSHA256 {
		return rep, refuse("store_manifest_mismatch")
	}
	b, bsha, err := storeBinding(ctx, sr.db)
	if err != nil || bsha != m.TimeBindingSHA256 || b.Zone != m.Zone || b.Provider != m.Provider || b.Origin != m.Origin {
		return rep, refuse("binding_mismatch")
	}
	sc, err := collect(ctx, sr, ids(m.PerConversation))
	if err != nil {
		return rep, refuse("counts_mismatch")
	}
	// the store holds no off-path event: every event of a scoped conversation is on its path.
	want := m.Counts
	want.OffPathSkipped = 0
	// closed form of the copied source tables: exact counts, placeholders without blob reference
	// or deletion flag. Service, job, belief and extraction rows of an execution copy are not
	// part of this equality.
	for q, n := range map[string]int{
		"SELECT count(*) FROM events":                                 want.Events,
		"SELECT count(*) FROM event_revisions":                        want.Events,
		"SELECT count(*) FROM occurrences":                            want.Occurrences,
		"SELECT count(*) FROM conversations":                          want.Conversations,
		"SELECT count(*) FROM artifacts":                              want.Artifacts,
		"SELECT count(*) FROM artifacts WHERE blob<>'' OR deleted<>0": 0,
		"SELECT count(*) FROM events WHERE deleted<>0":                0,
		"SELECT count(*) FROM conversations WHERE deleted<>0":         0,
	} {
		var got int
		if err := sr.db.QueryRowContext(ctx, q).Scan(&got); err != nil {
			return rep, err
		}
		if got != n {
			return rep, refuse("counts_mismatch")
		}
	}
	if sc.Counts != want || sc.Space != m.SpaceID || sc.Provider != m.Provider || sc.Origin != m.Origin || !reflect.DeepEqual(sc.Entries, m.PerConversation) {
		return rep, refuse("counts_mismatch")
	}
	if req.SnapshotPath != "" {
		expect := req.ExpectSnapshotSHA
		if expect == "" {
			expect = m.SnapshotSHA256
		}
		if expect != m.SnapshotSHA256 {
			return rep, refuse("snapshot_sha_mismatch")
		}
		rd, err := OpenSnapshot(ctx, req.SnapshotPath, expect)
		if err != nil {
			return rep, err
		}
		defer rd.Close()
		ss, err := collect(ctx, rd, ids(m.PerConversation))
		if err != nil {
			return rep, err
		}
		if err := rd.Recheck(); err != nil {
			return rep, err
		}
		if ss.Counts != m.Counts || !reflect.DeepEqual(ss.Entries, m.PerConversation) {
			return rep, refuse("snapshot_content_mismatch")
		}
		// the copied LOGICAL ROWS (bytes, ordinals, occurrences, revisions, placeholders, conversation
		// rows) must equal the snapshot's, independently of the candidate's own hash.
		if !reflect.DeepEqual(sc.Conversations, ss.Conversations) || !reflect.DeepEqual(sc.Events, ss.Events) || !reflect.DeepEqual(sc.Artifacts, ss.Artifacts) {
			return rep, refuse("snapshot_content_mismatch")
		}
	}
	return VerifyReport{Status: "ok", StoreManifestSHA256: sha, Conversations: len(m.PerConversation), Events: want.Events}, nil
}
