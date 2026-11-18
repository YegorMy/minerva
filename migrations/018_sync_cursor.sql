-- Parser state belongs to the committed file checkpoint and is loaded only
-- when that file needs work. Existing inputs get a cursor after one replay.
CREATE TABLE IF NOT EXISTS sync_jsonl_cursors (
 space_id TEXT NOT NULL, provider TEXT NOT NULL, origin TEXT NOT NULL, input TEXT NOT NULL,
 cursor BLOB NOT NULL,
 PRIMARY KEY(space_id,provider,origin,input),
 FOREIGN KEY(space_id,provider,origin,input) REFERENCES sync_file_checks(space_id,provider,origin,input) ON DELETE CASCADE
) WITHOUT ROWID;
-- A cursor can retain provider state and a partial SHA block from any of its
-- artifacts. Invalidate exactly those files when the deletion journal is applied.
CREATE TABLE IF NOT EXISTS sync_jsonl_artifacts (
 artifact_id TEXT NOT NULL REFERENCES artifacts(id), space_id TEXT NOT NULL,
 provider TEXT NOT NULL, origin TEXT NOT NULL, input TEXT NOT NULL,
 PRIMARY KEY(artifact_id,space_id,provider,origin,input),
 FOREIGN KEY(space_id,provider,origin,input) REFERENCES sync_jsonl_cursors(space_id,provider,origin,input) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS sync_jsonl_artifacts_input ON sync_jsonl_artifacts(space_id,provider,origin,input);
-- After an erasure the existing fingerprint and this LF offset are sufficient
-- to verify the externally owned prefix. No parser state or SHA block survives.
CREATE TABLE IF NOT EXISTS sync_jsonl_erased_prefix (
 space_id TEXT NOT NULL, provider TEXT NOT NULL, origin TEXT NOT NULL, input TEXT NOT NULL,
 end_offset INTEGER NOT NULL,
 PRIMARY KEY(space_id,provider,origin,input),
 FOREIGN KEY(space_id,provider,origin,input) REFERENCES sync_file_checks(space_id,provider,origin,input) ON DELETE CASCADE
) WITHOUT ROWID;
PRAGMA user_version = 18;
