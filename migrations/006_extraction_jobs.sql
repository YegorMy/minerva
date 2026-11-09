-- P2.1 jobs core (RFC-014 P2.0 checkpoint section 7, split). Registers only what the jobs core
-- uses. NOT registered here (later slices): extraction_applies, extraction_apply_members,
-- extraction_owned, extraction_window_install, extraction_lineage (P2.3 apply engine);
-- extraction_manifests, extraction_item_dispositions, extraction_time_binding (P2.2).
-- All tables are new and empty on existing stores: no data is moved.

-- Derived bodies are never read by bare sha: access and deletion go through the roots.
-- The logical artifact identity is (content sha, space, principal, canonical dependency-set digest):
-- identical bytes produced from different source sets are independent copies, each with its own
-- closure, roots and tombstone state.
CREATE TABLE extraction_artifacts (sha256 TEXT NOT NULL, space_id TEXT NOT NULL, principal TEXT NOT NULL, kind TEXT NOT NULL,
  source_deps_sha TEXT NOT NULL DEFAULT '',
  body BLOB, size INTEGER NOT NULL, state TEXT NOT NULL DEFAULT 'live',
  PRIMARY KEY(sha256, space_id, principal, source_deps_sha));
CREATE TABLE extraction_artifact_roots (sha256 TEXT NOT NULL, space_id TEXT NOT NULL, principal TEXT NOT NULL, source_deps_sha TEXT NOT NULL DEFAULT '',
  root_kind TEXT NOT NULL, root_id TEXT NOT NULL,
  PRIMARY KEY(sha256, space_id, principal, source_deps_sha, root_kind, root_id));
CREATE INDEX extraction_roots_root ON extraction_artifact_roots(root_kind, root_id);

-- The ledger policy is pinned at first use; later jobs must present the identical policy.
CREATE TABLE extraction_ledgers (ledger_id TEXT PRIMARY KEY, principal TEXT NOT NULL, space_id TEXT NOT NULL,
  mode TEXT NOT NULL,
  -- NULL = this dimension is not limited; zero and negative caps are never stored (budget_invalid).
  max_calls INTEGER CHECK (max_calls IS NULL OR max_calls > 0),
  max_metered_pico INTEGER CHECK (max_metered_pico IS NULL OR max_metered_pico > 0),
  max_unknown_attempts INTEGER CHECK (max_unknown_attempts IS NULL OR max_unknown_attempts > 0),
  max_calls_per_work INTEGER NOT NULL CHECK (max_calls_per_work > 0), price_table_id TEXT NOT NULL);

CREATE TABLE extraction_jobs (id TEXT PRIMARY KEY, space_id TEXT NOT NULL, principal TEXT NOT NULL, config_id TEXT NOT NULL, config_json TEXT NOT NULL,
  scope_json TEXT NOT NULL, ledger_id TEXT NOT NULL, price_table_id TEXT NOT NULL DEFAULT '', budget_json TEXT NOT NULL, apply_enabled INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL, lease_owner TEXT, lease_expires_at TEXT, created_at TEXT NOT NULL);

-- Observed/applied bookkeeping per conversation (the sketch's observed_scope and progress in one table).
CREATE TABLE extraction_progress (space_id TEXT NOT NULL, principal TEXT NOT NULL, conversation_id TEXT NOT NULL,
  observed_manifest TEXT NOT NULL DEFAULT '', observed_seq INTEGER NOT NULL DEFAULT 0, observed_windows_json TEXT NOT NULL DEFAULT '[]',
  applied_manifest TEXT NOT NULL DEFAULT '', source_status TEXT NOT NULL DEFAULT 'ok',
  PRIMARY KEY(space_id, principal, conversation_id));

CREATE TABLE extraction_work (work_key TEXT PRIMARY KEY, space_id TEXT NOT NULL, principal TEXT NOT NULL, conversation_id TEXT NOT NULL,
  window_key TEXT NOT NULL, config_id TEXT NOT NULL, ordinal INTEGER NOT NULL,
  current_epoch INTEGER NOT NULL DEFAULT 1, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', set_id TEXT NOT NULL DEFAULT '');
CREATE INDEX extraction_work_conv ON extraction_work(principal, conversation_id, state);
CREATE TABLE extraction_epochs (work_key TEXT NOT NULL REFERENCES extraction_work(work_key), epoch INTEGER NOT NULL,
  state TEXT NOT NULL, claim_seq INTEGER NOT NULL DEFAULT 0, claim_job_id TEXT, claim_attempt_id TEXT,
  guard_sha TEXT NOT NULL DEFAULT '', guard_json TEXT NOT NULL DEFAULT '',
  selected_attempt_id TEXT, selected_output_sha TEXT, reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(work_key, epoch));
CREATE TABLE extraction_tasks (job_id TEXT NOT NULL REFERENCES extraction_jobs(id), work_key TEXT NOT NULL REFERENCES extraction_work(work_key),
  outcome TEXT NOT NULL, PRIMARY KEY(job_id, work_key));
CREATE TABLE extraction_attempts (id TEXT PRIMARY KEY, job_id TEXT NOT NULL, work_key TEXT NOT NULL, epoch INTEGER NOT NULL,
  n INTEGER NOT NULL, runner_fingerprint TEXT NOT NULL,
  status TEXT NOT NULL,
  error_code TEXT NOT NULL DEFAULT '', output_sha TEXT, accepted INTEGER NOT NULL DEFAULT 0, disposition TEXT NOT NULL DEFAULT '',
  usage_json TEXT NOT NULL DEFAULT '{}', claim_seq INTEGER NOT NULL, reserve_pico INTEGER NOT NULL DEFAULT 0, guard_sha TEXT NOT NULL,
  result_sha TEXT NOT NULL DEFAULT '', late_result_sha TEXT NOT NULL DEFAULT '', started_at TEXT, finished_at TEXT);
CREATE INDEX extraction_attempts_work ON extraction_attempts(work_key, epoch);

-- Append-only ledger. Every row carries its own deltas, so totals are plain sums.
CREATE TABLE extraction_ledger (seq INTEGER PRIMARY KEY AUTOINCREMENT, ledger_id TEXT NOT NULL, job_id TEXT NOT NULL, attempt_id TEXT NOT NULL,
  kind TEXT NOT NULL,                                        -- reserve|settle|unknown|reconcile
  d_calls INTEGER NOT NULL DEFAULT 0, d_metered_pico INTEGER NOT NULL DEFAULT 0, d_open_pico INTEGER NOT NULL DEFAULT 0,
  d_unknown_pico INTEGER NOT NULL DEFAULT 0, d_unknown_attempts INTEGER NOT NULL DEFAULT 0,
  usage_json TEXT NOT NULL DEFAULT '{}', price_table_id TEXT NOT NULL DEFAULT '', at TEXT NOT NULL,
  operation_id TEXT NOT NULL DEFAULT '',                      -- reconcile: the operator key; 'late' marks late usage after recovery
  decision TEXT NOT NULL DEFAULT '', payload_sha TEXT NOT NULL DEFAULT '', expected_seq INTEGER,
  UNIQUE(ledger_id, attempt_id, kind, operation_id));
CREATE INDEX extraction_ledger_id ON extraction_ledger(ledger_id);
PRAGMA user_version = 6;
