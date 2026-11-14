-- Test-only conversion of captures back to the released v11 data shape.
ALTER TABLE extraction_captures RENAME TO captures_v12;
CREATE TABLE extraction_captures (work_key TEXT NOT NULL, epoch INTEGER NOT NULL, job_id TEXT NOT NULL, config_id TEXT NOT NULL,
 window_key TEXT NOT NULL, source_digest TEXT NOT NULL, window_set_digest TEXT NOT NULL,
 wire_sha256 TEXT NOT NULL, wire_bytes INTEGER NOT NULL, window_json TEXT NOT NULL,
 window_set_json TEXT NOT NULL, guard_sha TEXT NOT NULL, guard_json TEXT NOT NULL, created_at TEXT NOT NULL,
 PRIMARY KEY(work_key,epoch));
INSERT INTO extraction_captures SELECT c.work_key,c.epoch,c.job_id,c.config_id,c.window_key,c.source_digest,c.window_set_digest,
 c.wire_sha256,c.wire_bytes,c.window_json,s.window_set_json,c.guard_sha,c.guard_json,c.created_at
 FROM captures_v12 c JOIN extraction_window_sets s ON s.sha256=c.window_set_sha256;
DROP TABLE captures_v12;
DROP TABLE extraction_window_sets;
PRAGMA user_version=11;
