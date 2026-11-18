-- Filesystem metadata is a time-limited optimization of the verified digest.
CREATE TABLE IF NOT EXISTS sync_file_checks (
 space_id TEXT NOT NULL, provider TEXT NOT NULL, origin TEXT NOT NULL, input TEXT NOT NULL,
 stamp TEXT NOT NULL, verified_at INTEGER NOT NULL, relative_name TEXT NOT NULL,
 PRIMARY KEY(space_id,provider,origin,input),
 FOREIGN KEY(space_id,provider,origin,input) REFERENCES sync_inputs(space_id,provider,origin,input) ON DELETE CASCADE
) WITHOUT ROWID;
PRAGMA user_version = 17;
