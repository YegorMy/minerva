CREATE TABLE evidence_manifest_buckets (
 slot TEXT NOT NULL REFERENCES evidence_copies(slot) ON DELETE CASCADE,
 bucket INTEGER NOT NULL CHECK (bucket BETWEEN 0 AND 4095),
 sha256 TEXT NOT NULL, docs INTEGER NOT NULL CHECK (docs >= 0),
 PRIMARY KEY (slot, bucket)
) WITHOUT ROWID;
-- The v2 receipt cannot be used as a v3 pin. Physical indexes and their
-- change cursors stay usable while each slot acquires its first v3 receipt.
UPDATE generations SET manifest_sha256='' WHERE kind IN ('lexical','vector');
PRAGMA user_version=34;
