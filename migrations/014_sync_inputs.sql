CREATE TABLE IF NOT EXISTS sync_inputs (
 space_id TEXT NOT NULL, provider TEXT NOT NULL, origin TEXT NOT NULL,
 input TEXT NOT NULL, fingerprint TEXT NOT NULL,
 PRIMARY KEY (space_id, provider, origin, input)
) WITHOUT ROWID;
PRAGMA user_version = 14;
