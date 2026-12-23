package projection

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"

	"github.com/YegorMy/minerva/model"
)

const (
	ManifestSchema       = "g3-projection-manifest/1"
	ProjectionVersion    = "source-projection/1"
	StoreManifestVersion = "g3-store-manifest/1"
	// VisibleBytesDefinition names the definition of visible_bytes (the public split manifest's).
	VisibleBytesDefinition = "g3-split-visible-bytes/1"
)

// Counts are the measured sizes of a projection; VisibleBytes follows VisibleBytesDefinition.
type Counts struct {
	Conversations int `json:"conversations"`
	Events        int `json:"events"`
	Occurrences   int `json:"occurrences"`
	Artifacts     int `json:"artifacts"`
	Parts         int `json:"parts"`
	VisibleParts  int `json:"visible_parts"`
	// EngineVisibleParts counts parts under the engine's visible-parts/2 (hidden events and
	// whitespace-only parts included); it, not visible_bytes, determines extractor input.
	EngineVisibleParts int   `json:"engine_visible_parts"`
	VisibleBytes       int64 `json:"visible_bytes"`
	OffPathSkipped     int   `json:"off_path_skipped"`
}

type ConversationEntry struct {
	ID         string `json:"id"`
	PathEvents int    `json:"path_events"`
	PathSHA256 string `json:"path_sha256"`
}

// Manifest is the canonical projection manifest. It has no text, no creation time and no
// ConfigID (that belongs to each profile's run manifest).
type Manifest struct {
	Schema              string              `json:"schema"`
	ProjectionVersion   string              `json:"projection_version"`
	VisibleBytesDef     string              `json:"visible_bytes_definition"`
	EngineVisibleDef    string              `json:"engine_visible_parts_definition"`
	Split               string              `json:"split"`
	SnapshotSHA256      string              `json:"snapshot_sha256"`
	ScopeSHA256         string              `json:"scope_sha256"`
	ScopeCount          int                 `json:"scope_count"`
	TimeBindingSHA256   string              `json:"time_binding_sha256"`
	Zone                string              `json:"zone"`
	SourceNamespace     string              `json:"source_namespace"`
	SpaceID             string              `json:"space_id"`
	Provider            string              `json:"provider"`
	Origin              string              `json:"origin"`
	Counts              Counts              `json:"counts"`
	PerConversation     []ConversationEntry `json:"per_conversation"`
	StoreManifestSHA256 string              `json:"store_manifest_sha256"`
}

func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CanonicalJSON is the manifest as compact JSON (struct field order, no HTML escaping, one LF).
func (m Manifest) CanonicalJSON() ([]byte, error) {
	if m.PerConversation == nil {
		m.PerConversation = []ConversationEntry{}
	}
	return encodeJSON(m)
}

func validSplit(s string) bool { return s == "dev" || s == "cal" || s == "eval" }

func (m Manifest) validate() error {
	if len(m.PerConversation) == 0 || m.VisibleBytesDef != VisibleBytesDefinition || m.EngineVisibleDef != model.VisiblePartsVersion {
		return refuse("manifest_invalid")
	}
	ids := make([]string, len(m.PerConversation))
	for i, e := range m.PerConversation {
		if !validID(e.ID) || (i > 0 && e.ID <= ids[i-1]) {
			return refuse("manifest_invalid")
		}
		ids[i] = e.ID
	}
	if m.ScopeSHA256 != ScopeSHA(ids) {
		return refuse("manifest_invalid")
	}
	if m.Schema != ManifestSchema || m.ProjectionVersion != ProjectionVersion || !validSplit(m.Split) ||
		!isHex64(m.SnapshotSHA256) || !isHex64(m.ScopeSHA256) || !isHex64(m.TimeBindingSHA256) || !isHex64(m.StoreManifestSHA256) ||
		m.ScopeCount != len(m.PerConversation) || m.ScopeCount != m.Counts.Conversations {
		return refuse("manifest_invalid")
	}
	if m.SourceNamespace != Namespace(m.Split, m.SnapshotSHA256, m.ScopeSHA256, m.TimeBindingSHA256) {
		return refuse("manifest_invalid")
	}
	b := BindingFor(m.Provider, m.Origin, m.Zone)
	if b.Validate() != nil || b.SHA256() != m.TimeBindingSHA256 {
		return refuse("manifest_invalid")
	}
	return nil
}

// ReadManifest strictly decodes a projection manifest and checks its internal consistency.
func ReadManifest(path string) (Manifest, error) {
	var m Manifest
	b, err := readLimited(path, "manifest_unreadable")
	if err != nil {
		return m, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return Manifest{}, refuse("manifest_invalid")
	}
	if _, err := d.Token(); err != io.EOF {
		return Manifest{}, refuse("manifest_invalid")
	}
	if err := m.validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// StoreManifestSHA hashes exactly these logical rows of a store, in this order, each as one
// LF-terminated canonical JSON line after the version line:
//
//	conversation  (all columns incl. active leaf)           ORDER BY id
//	event         (id, conversation, current revision, deleted)       ORDER BY id
//	revision      (ids, digest, sha256 + length of body/raw/part_raw) ORDER BY event, revision
//	occurrence    (event, revision, artifact, locator, ordinal)       ORDER BY event, revision, artifact, locator
//	placeholder   (artifact id, space, digest, size, deleted, has_blob) ORDER BY id
//	binding       (scope key, binding sha, sha of binding JSON, active) ORDER BY key
//
// Service rows (import_runs, audit, contexts and their timestamps, FTS, watermarks) and the
// SQLite file bytes (WAL, page layout) are NOT part of it. The namespace is covered by the
// projection manifest, not by this hash (it is not stored in the source-only store).
func StoreManifestSHA(ctx context.Context, storeDir string) (string, error) {
	r, err := openStoreReader(ctx, storeDir)
	if err != nil {
		return "", err
	}
	defer r.Close()
	return storeHash(ctx, r.db)
}

func hex256(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func storeHash(ctx context.Context, db *sql.DB) (string, error) {
	h := sha256.New()
	h.Write([]byte(StoreManifestVersion + "\n"))
	line := func(w hash.Hash, tag string, v ...any) error {
		b, err := encodeJSON(append([]any{tag}, v...))
		if err != nil {
			return err
		}
		w.Write(b)
		return nil
	}
	each := func(query string, scan func(rs *sql.Rows) error) error {
		rs, err := db.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			if err := scan(rs); err != nil {
				return err
			}
		}
		return rs.Err()
	}
	steps := []struct {
		q    string
		scan func(rs *sql.Rows) error
	}{
		{"SELECT id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id,deleted FROM conversations ORDER BY id", func(rs *sql.Rows) error {
			var id, space, prov, origin, ext, title, parent, leaf string
			var del int
			if err := rs.Scan(&id, &space, &prov, &origin, &ext, &title, &parent, &leaf, &del); err != nil {
				return err
			}
			return line(h, "conversation", id, space, prov, origin, ext, title, parent, leaf, del)
		}},
		{"SELECT id,conversation_id,current_revision,deleted FROM events ORDER BY id", func(rs *sql.Rows) error {
			var id, conv string
			var rev int64
			var del int
			if err := rs.Scan(&id, &conv, &rev, &del); err != nil {
				return err
			}
			return line(h, "event", id, conv, rev, del)
		}},
		{"SELECT event_id,revision,artifact_id,digest,body,raw,part_raw FROM event_revisions ORDER BY event_id,revision", func(rs *sql.Rows) error {
			var id, art, dig string
			var rev int64
			var body, raw, pr []byte
			if err := rs.Scan(&id, &rev, &art, &dig, &body, &raw, &pr); err != nil {
				return err
			}
			return line(h, "revision", id, rev, art, dig, hex256(body), len(body), hex256(raw), len(raw), hex256(pr), len(pr))
		}},
		{"SELECT event_id,revision,artifact_id,locator,ordinal FROM occurrences ORDER BY event_id,revision,artifact_id,locator", func(rs *sql.Rows) error {
			var id, art, loc string
			var rev, ord int64
			if err := rs.Scan(&id, &rev, &art, &loc, &ord); err != nil {
				return err
			}
			return line(h, "occurrence", id, rev, art, loc, ord)
		}},
		{"SELECT id,space_id,digest,size,deleted,blob<>'' FROM artifacts ORDER BY id", func(rs *sql.Rows) error {
			var id, space, dig string
			var size int64
			var del, blob int
			if err := rs.Scan(&id, &space, &dig, &size, &del, &blob); err != nil {
				return err
			}
			return line(h, "placeholder", id, space, dig, size, del, blob != 0)
		}},
		{"SELECT space_id,provider,origin,scope_kind,scope_id,binding_sha256,binding_json,active FROM extraction_time_binding ORDER BY space_id,provider,origin,scope_kind,scope_id,binding_sha256", func(rs *sql.Rows) error {
			var space, prov, origin, kind, scope, sha, js string
			var active int
			if err := rs.Scan(&space, &prov, &origin, &kind, &scope, &sha, &js, &active); err != nil {
				return err
			}
			return line(h, "binding", space, prov, origin, kind, scope, sha, hex256([]byte(js)), active)
		}},
	}
	for _, s := range steps {
		if err := each(s.q, s.scan); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func storeBinding(ctx context.Context, db *sql.DB) (model.TimeBinding, string, error) {
	rs, err := db.QueryContext(ctx, "SELECT binding_sha256,binding_json FROM extraction_time_binding WHERE active=1")
	if err != nil {
		return model.TimeBinding{}, "", err
	}
	defer rs.Close()
	var b model.TimeBinding
	var sha string
	n := 0
	for rs.Next() {
		var js string
		if err := rs.Scan(&sha, &js); err != nil {
			return b, "", err
		}
		if json.Unmarshal([]byte(js), &b) != nil || b.SHA256() != sha {
			return model.TimeBinding{}, "", refuse("binding_mismatch")
		}
		n++
	}
	if n != 1 {
		return model.TimeBinding{}, "", refuse("binding_mismatch")
	}
	return b, sha, rs.Err()
}
