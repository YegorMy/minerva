-- P2.3a (apply intents, window units, ownership, installation, lineage). 001-008 are released and untouched.

CREATE TABLE extraction_applies (
  apply_id TEXT PRIMARY KEY, space_id TEXT NOT NULL, principal TEXT NOT NULL, job_id TEXT NOT NULL, kind TEXT NOT NULL,
  plan_sha TEXT NOT NULL, plan_artifact TEXT NOT NULL, guard_sha TEXT NOT NULL, set_guard_sha TEXT NOT NULL,
  guard_json TEXT NOT NULL, work_fences_json TEXT NOT NULL, work_fences_sha TEXT NOT NULL,
  state TEXT NOT NULL,                      -- intended|committed|stale|rejected|commit_unknown
  outcome TEXT NOT NULL DEFAULT '',         -- commit marker: applied|empty_applied (only ApplyGuarded writes it)
  reason TEXT NOT NULL DEFAULT '',
  claim_seq INTEGER NOT NULL DEFAULT 0, claim_owner TEXT NOT NULL DEFAULT '', claim_expires_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL);

CREATE TABLE extraction_window_units (      -- written once per (work, epoch) from the stored mapping
  work_key TEXT NOT NULL, epoch INTEGER NOT NULL, output_sha TEXT NOT NULL, unit_ix INTEGER NOT NULL, unit_id TEXT NOT NULL,
  apply_id TEXT NOT NULL DEFAULT '', state TEXT NOT NULL,   -- planned|committed
  PRIMARY KEY(work_key, epoch, unit_ix));

CREATE TABLE extraction_owned (
  apply_id TEXT NOT NULL, work_key TEXT NOT NULL, epoch INTEGER NOT NULL, member_unique TEXT NOT NULL, member_key_json TEXT NOT NULL,
  ref_id TEXT NOT NULL, ref_revision INTEGER NOT NULL, evidence_json TEXT NOT NULL,
  PRIMARY KEY(apply_id, member_unique),
  UNIQUE(work_key, epoch, member_unique));

CREATE TABLE extraction_window_install (
  space_id TEXT NOT NULL, principal TEXT NOT NULL, conversation_id TEXT NOT NULL, config_id TEXT NOT NULL,
  work_key TEXT NOT NULL, epoch INTEGER NOT NULL, window_key TEXT NOT NULL,
  install TEXT NOT NULL, outcome TEXT NOT NULL, complete INTEGER NOT NULL, source_digest TEXT NOT NULL,
  PRIMARY KEY(space_id, principal, conversation_id, config_id, work_key, epoch));
CREATE INDEX extraction_window_install_work ON extraction_window_install(work_key);

CREATE TABLE extraction_lineage (
  space_id TEXT NOT NULL, principal TEXT NOT NULL, conversation_id TEXT NOT NULL,
  ownership_version INTEGER NOT NULL, first_source_digest TEXT NOT NULL,
  PRIMARY KEY(space_id, principal, conversation_id));
PRAGMA user_version = 9;
