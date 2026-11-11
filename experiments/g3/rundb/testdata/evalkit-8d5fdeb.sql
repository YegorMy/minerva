-- Synthetic baseline generated using g3/rundb at 8d5fdeb, before evalkit move.
BEGIN TRANSACTION;
CREATE TABLE alloc_binding(
  scope TEXT PRIMARY KEY REFERENCES run(id), allocation_id TEXT NOT NULL, stage TEXT NOT NULL, cap_pico INTEGER NOT NULL,
  calls_cap INTEGER NOT NULL, parent TEXT NOT NULL, run_db_id TEXT NOT NULL, root TEXT NOT NULL, instance TEXT NOT NULL);
CREATE TABLE attempt(
  id TEXT PRIMARY KEY, task_id TEXT NOT NULL REFERENCES task(task_id), n INTEGER NOT NULL, claim_seq INTEGER NOT NULL,
  runner_fingerprint TEXT NOT NULL, status TEXT NOT NULL, error_code TEXT NOT NULL DEFAULT '', output_sha TEXT,
  output_json TEXT NOT NULL DEFAULT '', usage_json TEXT NOT NULL DEFAULT '{}', reserve_pico INTEGER NOT NULL DEFAULT 0,
  late_result_sha TEXT NOT NULL DEFAULT '', started_at TEXT, finished_at TEXT);
INSERT INTO "attempt" VALUES('accepted/a1','accepted',1,1,'baseline-fp','accepted','','7ddadbba0111224670fccd94c858ecbb9aede41424c18f25317fe68bc8af4a63','{"answer":"synthetic"}','{"adapter_attempts":0,"provider_requests":null,"input_tokens":null,"output_tokens":null,"cache_read_tokens":null,"cache_write_tokens":null,"reasoning_tokens":null,"cost":{"amount":null,"source":""}}',100,'','2026-11-10T12:00:00Z','2026-11-10T12:00:01Z');
INSERT INTO "attempt" VALUES('unknown/a1','unknown',1,1,'baseline-fp','unknown','','7ddadbba0111224670fccd94c858ecbb9aede41424c18f25317fe68bc8af4a63','{"answer":"synthetic"}','{"adapter_attempts":0,"provider_requests":null,"input_tokens":null,"output_tokens":null,"cache_read_tokens":null,"cache_write_tokens":null,"reasoning_tokens":null,"cost":{"amount":null,"source":""}}',100,'','2026-11-10T12:00:00Z','2026-11-10T12:00:01Z');
INSERT INTO "attempt" VALUES('running/a1','running',1,1,'baseline-fp','running','',NULL,'','{}',100,'','2026-11-10T12:00:00Z',NULL);
INSERT INTO "attempt" VALUES('closed-task/a1','closed-task',1,1,'baseline-fp','accepted','','7ddadbba0111224670fccd94c858ecbb9aede41424c18f25317fe68bc8af4a63','{"answer":"synthetic"}','{"adapter_attempts":0,"provider_requests":null,"input_tokens":null,"output_tokens":null,"cache_read_tokens":null,"cache_write_tokens":null,"reasoning_tokens":null,"cost":{"amount":null,"source":""}}',100,'','2026-11-10T12:00:00Z','2026-11-10T12:00:01Z');
CREATE TABLE ledger(
  seq INTEGER PRIMARY KEY AUTOINCREMENT, stage TEXT NOT NULL, attempt_id TEXT NOT NULL, kind TEXT NOT NULL,
  billing TEXT NOT NULL, delta_pico INTEGER, input_tokens INTEGER, output_tokens INTEGER, at TEXT NOT NULL);
INSERT INTO "ledger" VALUES(1,'open','accepted/a1','reserve','metered',100,NULL,NULL,'2026-11-10T12:00:00Z');
INSERT INTO "ledger" VALUES(2,'open','accepted/a1','settle','metered',-70,NULL,NULL,'2026-11-10T12:00:01Z');
INSERT INTO "ledger" VALUES(3,'open','unknown/a1','reserve','metered',100,NULL,NULL,'2026-11-10T12:00:00Z');
INSERT INTO "ledger" VALUES(4,'open','unknown/a1','unknown','metered',0,NULL,NULL,'2026-11-10T12:00:01Z');
INSERT INTO "ledger" VALUES(5,'open','running/a1','reserve','metered',100,NULL,NULL,'2026-11-10T12:00:00Z');
INSERT INTO "ledger" VALUES(6,'closed','closed-task/a1','reserve','metered',100,NULL,NULL,'2026-11-10T12:00:00Z');
INSERT INTO "ledger" VALUES(7,'closed','closed-task/a1','settle','metered',-70,NULL,NULL,'2026-11-10T12:00:01Z');
CREATE TABLE run(
  id TEXT PRIMARY KEY, kind TEXT NOT NULL, plan_sha TEXT NOT NULL, allocation_id TEXT NOT NULL,
  allocation_state TEXT NOT NULL DEFAULT 'open', identity_json TEXT NOT NULL, instance_id TEXT NOT NULL,
  lease_owner TEXT, lease_expires_at TEXT);
INSERT INTO "run" VALUES('open','answer','7ea8153a62a4921d3d1405ae9f56d4a74bd48c7f46d562260276dbd030d6fe75','baseline-open','open','{"Scope":"open","Kind":"answer","PlanSHA":"7ea8153a62a4921d3d1405ae9f56d4a74bd48c7f46d562260276dbd030d6fe75","AllocationID":"baseline-open","StageCapPico":1000,"CallsCap":12,"Billing":"metered","MaxAttempts":2,"Retry":["transport"],"Extra":"synthetic-baseline"}','16fd36ae7713858b',NULL,NULL);
INSERT INTO "run" VALUES('closed','answer','7ea8153a62a4921d3d1405ae9f56d4a74bd48c7f46d562260276dbd030d6fe75','baseline-closed','closed','{"Scope":"closed","Kind":"answer","PlanSHA":"7ea8153a62a4921d3d1405ae9f56d4a74bd48c7f46d562260276dbd030d6fe75","AllocationID":"baseline-closed","StageCapPico":1000,"CallsCap":12,"Billing":"metered","MaxAttempts":2,"Retry":["transport"],"Extra":"synthetic-baseline"}','32096a1842d9a570',NULL,NULL);
INSERT INTO "run" VALUES('anthropic','answer','7ea8153a62a4921d3d1405ae9f56d4a74bd48c7f46d562260276dbd030d6fe75','baseline-anthropic','open','{"Scope":"anthropic","Kind":"answer","PlanSHA":"7ea8153a62a4921d3d1405ae9f56d4a74bd48c7f46d562260276dbd030d6fe75","AllocationID":"baseline-anthropic","StageCapPico":1000,"CallsCap":12,"Billing":"metered","MaxAttempts":2,"Retry":[],"Extra":"synthetic-baseline","Funding":{"source":"anthropic","ledger_path":"/synthetic/anthropic-ledger.jsonl","total_cap_pico":100000000000000}}','5b23313015622f7f',NULL,NULL);
CREATE TABLE task(
  task_id TEXT PRIMARY KEY, kind TEXT NOT NULL, budget_scope TEXT NOT NULL REFERENCES run(id), cell TEXT, qid_opaque TEXT NOT NULL,
  request_sha TEXT NOT NULL, state TEXT NOT NULL, claim_seq INTEGER NOT NULL DEFAULT 0, selected_attempt_id TEXT, selected_output_sha TEXT);
INSERT INTO "task" VALUES('accepted','answer','open','raw','synthetic-q','1f58b9145b24d108d7ac38887338b3ea3229833b9c1e418250343f907bfd1047','accepted',1,'accepted/a1','7ddadbba0111224670fccd94c858ecbb9aede41424c18f25317fe68bc8af4a63');
INSERT INTO "task" VALUES('unknown','answer','open','raw','synthetic-q','1f58b9145b24d108d7ac38887338b3ea3229833b9c1e418250343f907bfd1047','unknown',1,NULL,NULL);
INSERT INTO "task" VALUES('running','answer','open','raw','synthetic-q','1f58b9145b24d108d7ac38887338b3ea3229833b9c1e418250343f907bfd1047','running',1,NULL,NULL);
INSERT INTO "task" VALUES('closed-task','answer','closed','raw','synthetic-q','1f58b9145b24d108d7ac38887338b3ea3229833b9c1e418250343f907bfd1047','accepted',1,'closed-task/a1','7ddadbba0111224670fccd94c858ecbb9aede41424c18f25317fe68bc8af4a63');
CREATE INDEX attempt_task ON attempt(task_id);
CREATE INDEX ledger_attempt ON ledger(attempt_id);
DELETE FROM "sqlite_sequence";
INSERT INTO "sqlite_sequence" VALUES('ledger',7);
COMMIT;
