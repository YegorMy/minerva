-- P2.2a (source / capture / durable observation). 006 is released and untouched; this migration only
-- adds. No data is moved except the two derived initial values below.

-- Ordered observations: last_probe_* is the probe signal (hash, status, reason) recorded with the
-- last observation outcome, compared by DiffProbes; status_seq is the seq of the last applied
-- observation or status write (CAS for MarkSourceStatus and RecordObserved).
ALTER TABLE extraction_progress ADD COLUMN last_probe_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE extraction_progress ADD COLUMN last_probe_status TEXT NOT NULL DEFAULT '';
ALTER TABLE extraction_progress ADD COLUMN last_probe_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE extraction_progress ADD COLUMN status_seq INTEGER NOT NULL DEFAULT 0;
UPDATE extraction_progress SET status_seq=observed_seq;

-- Monotonic observation counter per (space, principal). Floor: MAX(observed_seq) already issued by P2.1.
CREATE TABLE extraction_observe_seq (space_id TEXT NOT NULL, principal TEXT NOT NULL, seq INTEGER NOT NULL,
  PRIMARY KEY(space_id, principal));
INSERT INTO extraction_observe_seq(space_id, principal, seq)
  SELECT space_id, principal, MAX(observed_seq) FROM extraction_progress GROUP BY space_id, principal;

-- Immutable time bindings; at most one active row per (space, provider, origin, scope).
CREATE TABLE extraction_time_binding (space_id TEXT NOT NULL, provider TEXT NOT NULL, origin TEXT NOT NULL,
  scope_kind TEXT NOT NULL, scope_id TEXT NOT NULL, binding_sha256 TEXT NOT NULL, binding_json TEXT NOT NULL,
  active INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL,
  PRIMARY KEY(space_id, provider, origin, scope_kind, scope_id, binding_sha256));
CREATE UNIQUE INDEX extraction_time_binding_active ON extraction_time_binding(space_id, provider, origin, scope_kind, scope_id) WHERE active=1;

-- Exact capture of a window before dispatch: hashes, refs and offsets only, NO text. The wire
-- bytes live in extraction_artifacts (kind window_input) under the epoch root with the full AND
-- source-dependency closure of the guard, so deletion tombstones them and reads re-authorize.
CREATE TABLE extraction_captures (work_key TEXT NOT NULL, epoch INTEGER NOT NULL, job_id TEXT NOT NULL, config_id TEXT NOT NULL,
  window_key TEXT NOT NULL, source_digest TEXT NOT NULL, window_set_digest TEXT NOT NULL,
  wire_sha256 TEXT NOT NULL, wire_bytes INTEGER NOT NULL,
  window_json TEXT NOT NULL, window_set_json TEXT NOT NULL, guard_sha TEXT NOT NULL, guard_json TEXT NOT NULL, created_at TEXT NOT NULL,
  PRIMARY KEY(work_key, epoch));
PRAGMA user_version = 7;
