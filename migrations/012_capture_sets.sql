-- Full window sets are immutable, content-addressed metadata. Their exact JSON
-- is retained once; the semantic window_set_digest on each capture is unchanged.
-- The storage layer transfers v11 rows and replaces extraction_captures in the
-- same transaction before committing this version.
CREATE TABLE extraction_window_sets (
  sha256 TEXT PRIMARY KEY,
  window_set_json TEXT NOT NULL
);
CREATE TABLE extraction_captures_v12 (
  work_key TEXT NOT NULL, epoch INTEGER NOT NULL, job_id TEXT NOT NULL, config_id TEXT NOT NULL,
  window_key TEXT NOT NULL, source_digest TEXT NOT NULL, window_set_digest TEXT NOT NULL,
  wire_sha256 TEXT NOT NULL, wire_bytes INTEGER NOT NULL, window_json TEXT NOT NULL,
  window_set_sha256 TEXT NOT NULL REFERENCES extraction_window_sets(sha256),
  guard_sha TEXT NOT NULL, guard_json TEXT NOT NULL, created_at TEXT NOT NULL,
  PRIMARY KEY(work_key, epoch)
);
PRAGMA user_version = 12;
