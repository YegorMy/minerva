-- P2.2b-b1 (processing fence, immutable mapping, window outcomes). 006/007 are released and untouched.
-- Not registered in migrations.Ordered by the red-test commit: the implementation registers it, bumps
-- Version to 8 and adjusts the version asserts and downgradeToV6 of stage_migration_test.go.

-- AcquireProcessingLease (and a takeover by the legacy AcquireLease) after expiry: lease_term+1; renew keeps it.
ALTER TABLE extraction_jobs ADD COLUMN lease_term INTEGER NOT NULL DEFAULT 0;

CREATE TABLE extraction_mappings (
  work_key TEXT NOT NULL, epoch INTEGER NOT NULL,
  selected_output_sha TEXT NOT NULL, mapper_id TEXT NOT NULL,
  config_id TEXT NOT NULL, job_id TEXT NOT NULL, lease_term INTEGER NOT NULL,
  outcome TEXT NOT NULL,                 -- empty|all_rejected|mapped
  items_total INTEGER NOT NULL, items_accepted INTEGER NOT NULL, items_rejected INTEGER NOT NULL,
  counts_json TEXT NOT NULL, evidence_causes_json TEXT NOT NULL,
  body_sha256 TEXT NOT NULL,             -- artifact kind 'mapping', root epoch, full AND deps of the capture
  record_sha256 TEXT NOT NULL,           -- digest of the immutable fields (WITHOUT Currency)
  created_at TEXT NOT NULL,
  PRIMARY KEY(work_key, epoch, selected_output_sha, mapper_id));

CREATE TABLE extraction_window_outcomes (  -- schema_invalid and other non-mapping outcomes after accept
  work_key TEXT NOT NULL, epoch INTEGER NOT NULL, attempt_id TEXT NOT NULL,
  output_sha TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL, cause TEXT NOT NULL DEFAULT '',
  job_id TEXT NOT NULL, lease_term INTEGER NOT NULL, created_at TEXT NOT NULL,
  PRIMARY KEY(work_key, epoch, attempt_id));
